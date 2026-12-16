package newznab

import (
	"bytes"
	"crypto/sha256"
	"encoding/xml"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/safefetch"
)

type recentHeadKey struct{}

type recentPage struct {
	key            [32]byte
	generation     string
	etag, modified string
	body           []byte
	interval       time.Duration
}

func (c *Client) recentPollInterval(cfg config.Indexer) time.Duration {
	generation := searchIdentity(cfg)
	c.recentMu.Lock()
	defer c.recentMu.Unlock()
	if c.recentHead.generation == generation {
		return c.recentHead.interval
	}
	return 0
}

func (c *Client) conditionalRecent(req *http.Request, id config.Identity) recentPage {
	generation, _ := req.Context().Value(recentHeadKey{}).(string)
	if generation == "" {
		return recentPage{}
	}
	key := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%v", generation, req.URL.String(), id.Fingerprint())))
	c.recentMu.Lock()
	page := c.recentHead
	c.recentMu.Unlock()
	if page.key != key {
		return recentPage{key: key, generation: generation}
	}
	if page.etag != "" {
		req.Header.Set("If-None-Match", page.etag)
	}
	if page.modified != "" {
		req.Header.Set("If-Modified-Since", page.modified)
	}
	return page
}

func (c *Client) saveRecent(req *http.Request, resp *http.Response, page recentPage, body []byte) {
	if page.generation == "" {
		return
	}
	page.body, page.etag, page.modified = nil, "", ""
	page.interval = recentInterval(resp.Header.Get("Cache-Control"), body)
	// Keep at most one modest page. A larger one can still supply its TTL.
	sameOrigin := resp.Request == nil || safefetch.SameOrigin(req.URL.String(), resp.Request.URL.String())
	if sameOrigin && len(body) <= 2<<20 && !strings.Contains(strings.ToLower(resp.Header.Get("Cache-Control")), "no-store") {
		page.etag = resp.Header.Get("ETag")
		page.modified = resp.Header.Get("Last-Modified")
		if page.etag != "" || page.modified != "" {
			page.body = body
		}
	}
	c.recentMu.Lock()
	c.recentHead = page
	c.recentMu.Unlock()
}

func recentInterval(cacheControl string, body []byte) time.Duration {
	var seconds int64
	for _, directive := range strings.Split(cacheControl, ",") {
		name, value, _ := strings.Cut(strings.TrimSpace(directive), "=")
		if strings.EqualFold(name, "max-age") {
			n, _ := strconv.ParseInt(strings.Trim(value, `"`), 10, 64)
			seconds = max(seconds, n)
		}
	}
	dec := xml.NewDecoder(bytes.NewReader(body))
	// The TTL is channel metadata. Stop before reading release bodies.
	for {
		token, err := dec.Token()
		if err != nil {
			break
		}
		start, ok := token.(xml.StartElement)
		if !ok {
			continue
		}
		if start.Name.Local == "item" {
			break
		}
		if start.Name.Local == "ttl" {
			var minutes int64
			if dec.DecodeElement(&minutes, &start) == nil {
				seconds = max(seconds, min(minutes, 1440)*60)
			}
			break
		}
	}
	return time.Duration(min(seconds, 86400)) * time.Second
}
