package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/identity"
)

// An original file is redirected twice: to a hop address without the grant,
// and from there to the provider. A balancer sends the hop to either server.
func TestRedirectedFileOnEitherServer(t *testing.T) {
	// Never contacted: the test stops at the redirect.
	const provider = "https://1.1.1.1/movie.mp4"
	pair := newServerPairWith(t, pairOptions{accept: true, direct: provider})
	ctx := t.Context()
	a, b := pair.apps[0], pair.apps[1]
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	until(t, "capable peer", func() bool {
		_, _ = a.cluster.Nodes(ctx)
		_, _, ab := a.fullServerPeer(ctx, b.cluster.Self().ID)
		_, _, ba := b.fullServerPeer(ctx, a.cluster.Self().ID)
		return ab && ba && a.plays.Enabled() && b.plays.Enabled()
	})
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	check(err)
	token, err := grants.Issue(ctx, pair.owner, nil, "vela", core.Device{ID: "tv"})
	check(err)
	_, err = grants.IssueRefresh(ctx, "vela", token, core.Device{ID: "tv"})
	check(err)
	app := &balancedApp{t: t, pair: pair, header: http.Header{"Authorization": {"Bearer " + token}, "X-Vela-Device-Id": {"tv"}}}
	var plan struct {
		SessionID string
		Paths     []struct{ URL, Transport string }
	}
	check(json.Unmarshal(app.call("POST", "/vela/v0/playback", fmt.Sprintf(`{"idempotencyKey":"start-tv","titleId":%q,"client":{"device":{"id":"tv"},"maxWidth":1920,"maxHeight":1080,"containers":["mp4"],"videoCodecs":["h264"],"audioCodecs":["aac"],"hls":true}}`, ids.RatingKeyGUID(pair.title.Key))), &plan))
	if len(plan.Paths) == 0 || plan.Paths[0].Transport == "hls" {
		t.Fatalf("no original file path: %+v", plan)
	}
	file := plan.Paths[0].URL

	// A player follows a redirect by hand here, so that each step can go to a
	// chosen server, and it sends no account headers to a media address.
	plain := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	get := func(server int, path string) (*http.Response, []byte) {
		t.Helper()
		r, err := http.NewRequestWithContext(ctx, http.MethodGet, pair.urls[server]+path, nil)
		check(err)
		r.Header.Set("Range", "bytes=100-199")
		resp, err := plain.Do(r)
		check(err)
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		check(err)
		return resp, body
	}
	hop := func(server int) string {
		t.Helper()
		resp, _ := get(server, file)
		location := resp.Header.Get("Location")
		if resp.StatusCode != http.StatusTemporaryRedirect || location == provider {
			t.Fatalf("file on server %d: %d %q", server, resp.StatusCode, location)
		}
		base, err := url.Parse(file)
		check(err)
		next, err := base.Parse(location)
		check(err)
		return next.RequestURI()
	}
	// The hop answers with the provider's address, or with the bytes itself.
	follow := func(server int, path string) {
		t.Helper()
		resp, body := get(server, path)
		redirected := resp.StatusCode == http.StatusTemporaryRedirect && resp.Header.Get("Location") == provider
		relayed := resp.StatusCode == http.StatusPartialContent && bytes.Equal(body, pair.media[100:200])
		if !redirected && !relayed {
			t.Fatalf("hop on server %d: %d %q", server, resp.StatusCode, resp.Header.Get("Location"))
		}
	}
	gone := func(server int, path string) {
		t.Helper()
		if resp, _ := get(server, path); resp.StatusCode != http.StatusNotFound {
			t.Fatalf("spent or made-up hop on server %d: %d", server, resp.StatusCode)
		}
	}
	// A player that reads in pieces sends If-Range, which is never redirected:
	// the bytes come from the server itself. The same read on the server that
	// takes over must get the rest of the same file.
	head, err := http.NewRequestWithContext(ctx, http.MethodHead, pair.urls[0]+file, nil)
	check(err)
	described, err := plain.Do(head)
	check(err)
	described.Body.Close()
	tag := described.Header.Get("Etag")
	if tag == "" {
		t.Fatalf("no ETag: %d", described.StatusCode)
	}
	piece := func(server int) {
		t.Helper()
		r, err := http.NewRequestWithContext(ctx, http.MethodGet, pair.urls[server]+file, nil)
		check(err)
		r.Header.Set("Range", "bytes=200-299")
		r.Header.Set("If-Range", tag)
		resp, err := plain.Do(r)
		check(err)
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		check(err)
		if resp.StatusCode != http.StatusPartialContent || resp.Header.Get("Etag") != tag || !bytes.Equal(body, pair.media[200:300]) {
			t.Fatalf("piece on server %d: %d %q (was %q), %d bytes", server, resp.StatusCode, resp.Header.Get("Etag"), tag, len(body))
		}
	}
	piece(0)
	piece(1)
	// All of them are minted before any is used: after one, the next second
	// step relays and there is no further hop.
	healthy, lost, late := hop(0), hop(1), hop(0)
	follow(1, healthy)
	gone(1, healthy)

	// The server that made the hops dies before the app follows them.
	a.plays.Close()
	until(t, "the lease lapses", func() bool {
		record, err := b.plays.Lookup(ctx, "vela", plan.SessionID)
		return err == nil && !record.Pending
	})
	forged := lost[:strings.LastIndex(lost, "/file")-4] + "AAAA/file"
	gone(1, forged)
	follow(1, lost)
	// A player goes on reading the address it was sent to.
	follow(1, lost)
	follow(1, late)
	gone(1, forged)
	follow(1, file)
	piece(1)
}
