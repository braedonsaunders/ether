package newznab

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const nzbGetCategory = "ether-descriptor"

// NZBGet is an optional acquire-only client for selected Newznab indexers.
// The operator configures a dedicated category and a SCAN extension that
// atomically writes NZB files into a directory shared with Ether.
type NZBGet struct {
	endpoint string
	handoff  string
	username string
	password string
	client   *http.Client
}

// NZBGetFromEnv loads the opt-in descriptor handoff configuration. The
// configured server receives only same-origin links for selected indexers.
func NZBGetFromEnv() (*NZBGet, error) {
	rpc := strings.TrimSpace(os.Getenv("ETHER_NZBGET_RPC_URL"))

	dir := strings.TrimSpace(os.Getenv("ETHER_NZBGET_HANDOFF_DIR"))
	user := os.Getenv("ETHER_NZBGET_USERNAME")
	passwordFile := os.Getenv("ETHER_NZBGET_PASSWORD_FILE")
	if rpc == "" && dir == "" && user == "" && passwordFile == "" {
		return nil, nil
	}
	u, err := url.Parse(rpc)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") ||
		u.User != nil || u.Fragment != "" || u.RawQuery != "" || !strings.HasSuffix(u.Path, "/jsonrpc") {
		return nil, errors.New("NZBGet: set ETHER_NZBGET_RPC_URL to the owner's HTTP(S) /jsonrpc endpoint without credentials")
	}
	if !filepath.IsAbs(dir) {
		return nil, errors.New("NZBGet: set an absolute ETHER_NZBGET_HANDOFF_DIR")
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return nil, errors.New("NZBGet: the descriptor handoff directory is unavailable")
	}
	var password string
	if passwordFile != "" {
		f, err := os.Open(passwordFile)
		if err != nil {
			return nil, errors.New("NZBGet: cannot open the configured password file")
		}
		data, err := io.ReadAll(io.LimitReader(f, 4097))
		f.Close()
		if err != nil || len(data) > 4096 {
			return nil, errors.New("NZBGet: cannot read the configured password file")
		}
		password = strings.TrimRight(string(data), "\r\n")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &NZBGet{
		endpoint: u.String(), handoff: dir, username: user, password: password,
		client: &http.Client{Transport: transport, Timeout: 5 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}, nil
}

func (n *NZBGet) rpc(ctx context.Context, method string, params []any, result any) error {
	body, err := json.Marshal(struct {
		Method string `json:"method"`
		Params []any  `json:"params"`
		ID     int    `json:"id"`
	}{method, params, 1})
	if err != nil {
		return errors.New("NZBGet: invalid RPC parameters")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.endpoint, bytes.NewReader(body))
	if err != nil {
		return errors.New("NZBGet: cannot construct RPC request")
	}
	req.Header.Set("Content-Type", "application/json")
	if n.username != "" || n.password != "" {
		req.SetBasicAuth(n.username, n.password)
	}
	resp, err := n.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("NZBGet: RPC unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("NZBGet: RPC returned HTTP %d", resp.StatusCode)
	}
	var envelope struct {
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&envelope) != nil ||
		(len(envelope.Error) > 0 && string(envelope.Error) != "null") ||
		json.Unmarshal(envelope.Result, result) != nil {
		return errors.New("NZBGet: RPC refused the request")
	}
	return nil
}

func (n *NZBGet) fetch(ctx context.Context, target string, maxBytes int64, reserve func() error) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	root, err := os.OpenRoot(n.handoff)
	if err != nil {
		return nil, errors.New("NZBGet: the descriptor handoff directory is unavailable")
	}
	defer root.Close()
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, errors.New("NZBGet: cannot allocate a handoff name")
	}
	name := "ether-" + hex.EncodeToString(nonce[:]) + ".nzb"
	if err := reserve(); err != nil {
		return nil, err
	}
	var job int
	if err := n.rpc(ctx, "append", []any{name, target, nzbGetCategory, 0, false, true, "", 0, "ALL"}, &job); err != nil {
		return nil, err
	}
	if job <= 0 {
		return nil, errors.New("NZBGet: did not accept the paused job")
	}
	defer func() {
		cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer stop()
		var deleted bool
		_ = n.rpc(cleanup, "editqueue", []any{"GroupDelete", "", []int{job}}, &deleted)
		_ = root.Remove(name)
	}()
	tick := time.NewTicker(150 * time.Millisecond)
	defer tick.Stop()
	for {
		info, err := root.Lstat(name)
		switch {
		case err == nil:
			if !info.Mode().IsRegular() || info.Size() > maxBytes {
				return nil, errors.New("NZBGet: invalid or oversized descriptor handoff")
			}
			f, err := root.Open(name)
			if err != nil {
				return nil, errors.New("NZBGet: cannot open descriptor handoff")
			}
			body, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
			f.Close()
			if err != nil || int64(len(body)) > maxBytes {
				return nil, errors.New("NZBGet: cannot read the bounded descriptor handoff")
			}
			return body, nil
		case !errors.Is(err, os.ErrNotExist):
			return nil, errors.New("NZBGet: cannot inspect descriptor handoff")
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("NZBGet: descriptor handoff did not complete: %w", ctx.Err())
		case <-tick.C:
		}
	}
}

func validDownloadPath(base string, target *url.URL) bool {
	u, err := url.Parse(base)
	if err != nil || target.RawPath != "" || target.RawQuery == "" {
		return false
	}
	root := strings.TrimSuffix(strings.TrimSuffix(u.Path, "/"), "/api")
	return root != "" && target.Path == root+"/download"
}
