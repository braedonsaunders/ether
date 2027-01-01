package debrid

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func scriptedMedia(t *testing.T, svc *Service, kind string, rt roundTripFunc) *remoteFile {
	client := &http.Client{Transport: rt}
	e := NewEngine(svc, EngineOptions{HTTPClient: client, HedgeClient: client, HedgeDelay: -1})
	t.Cleanup(func() { e.Close() })
	p := Payload{Provider: "account", Kind: kind, InfoHash: testHash, TorrentID: "7", FileID: "1", Path: "Movie.mkv", Size: 1000000, URL: "https://1.download.real-debrid.com/old", Link: "https://rd.example/d/7", Expires: time.Now().Add(time.Hour)}
	f := e.newFile("movie", p)
	t.Cleanup(f.cancel)
	return f
}

func mediaAnswer(r *http.Request, status int) *http.Response {
	resp := &http.Response{Request: r, StatusCode: status, Header: make(http.Header), Body: http.NoBody}
	if status == 206 {
		resp.Header.Set("Content-Range", "bytes 10-12/1000000")
		resp.Body = io.NopCloser(strings.NewReader("abc"))
		resp.ContentLength = 3
	}
	return resp
}

func readScriptedRange(t *testing.T, f *remoteFile) error {
	t.Helper()
	body, _, _, err := f.rangeGet(core.WithExplicitPlay(t.Context()), 10, 12, true)
	if err != nil {
		return err
	}
	defer body.Close()
	b, err := io.ReadAll(body)
	if err != nil || string(b) != "abc" {
		t.Fatalf("read %q, %v", b, err)
	}
	return nil
}

func TestRealDebridMediaTraffic(t *testing.T) {
	for _, tc := range []struct {
		name, kind    string
		status        int
		reason, after string
		pause         time.Duration
	}{
		{"limit", "realdebrid", 509, "", "", mediaPauseLimit},
		{"named", "realdebrid", 503, "bytes_limit_reached", "", mediaPauseLimit},
		{"retry after", "realdebrid", 509, "", "17", 17 * time.Second},
		{"ordinary", "realdebrid", 503, "", "", 0},
		{"other reason", "realdebrid", 503, "busy", "", 0},
		{"other provider", "alldebrid", 503, "bytes_limit_reached", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				opts := scriptedOptions(t)
				var p Provider = newRealDebrid(testKey, opts)
				if tc.kind == "alldebrid" {
					p = newAllDebrid(testKey, opts)
				}
				svc := scriptedService(tc.kind, p)
				calls := 0
				f := scriptedMedia(t, svc, tc.kind, func(r *http.Request) (*http.Response, error) {
					calls++
					resp := mediaAnswer(r, tc.status)
					resp.Header.Set("X-Error", tc.reason)
					resp.Header.Set("Retry-After", tc.after)
					return resp, nil
				})
				start := time.Now()
				err := readScriptedRange(t, f)
				other := svc.checkMediaPaused("account", "https://other.example/file")
				if tc.pause == 0 {
					if calls != 4 || !errors.Is(err, core.ErrSourceUnavailable) || other != nil {
						t.Fatalf("calls %d, %v, pause %v", calls, err, other)
					}
					return
				}
				if calls != 1 || time.Since(start) != 0 || !errors.Is(err, ErrRateLimited) || !errors.Is(other, ErrRateLimited) || !core.SourceRetryAt(other).Equal(start.Add(tc.pause)) {
					t.Fatalf("calls %d, %v, pause %v until %v", calls, err, other, core.SourceRetryAt(other))
				}
			})
		})
	}
}

func TestMediaTrafficMovesPlay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rd := newRealDebrid(testKey, scriptedOptions(t))
		tb := newTorBox(testKey, scriptedOptions(t, tbReply("mylist", strings.Replace(readyTBRow, "1500000000", "1000000", 1)), tbReply("requestdl", `"https://cdn.example/new"`)))
		tb.rememberKnown(testHash, "77")
		cfg := config.Debrid{CachedOnly: true, Providers: []config.DebridProvider{
			{ID: "account", Kind: rd.Kind(), APIKey: testKey, Enabled: true},
			{ID: "alternate", Kind: tb.Kind(), APIKey: testKey, Enabled: true},
		}}
		svc := NewService(cfg, Options{NewProvider: func(pc config.DebridProvider, _ ProviderOptions) (Provider, error) {
			if pc.Kind == tb.Kind() {
				return tb, nil
			}
			return rd, nil
		}})
		calls := 0
		f := scriptedMedia(t, svc, rd.Kind(), func(r *http.Request) (*http.Response, error) {
			calls++
			if r.URL.Path == "/old" {
				return mediaAnswer(r, 509), nil
			}
			return mediaAnswer(r, 206), nil
		})
		if err := readScriptedRange(t, f); err != nil || calls != 2 {
			t.Fatalf("calls %d, %v", calls, err)
		}
	})
}
