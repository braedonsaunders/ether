package livetv

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestInitialProviderAnswers(t *testing.T) {
	for _, limit := range []int{0, 1} {
		for _, code := range []int{401, 403, 404, 410, 429, 458, 500, 501, 503, 509, 520, 200, 0, -1, -2, -3} {
			t.Run(fmt.Sprintf("limit%d/%d", limit, code), func(t *testing.T) {
				t.Parallel()
				var calls atomic.Int32
				var start atomic.Int64
				client := &http.Client{Transport: lifecycleTransport(func(r *http.Request) (*http.Response, error) {
					resp := &http.Response{StatusCode: 200, Header: http.Header{}, Body: http.NoBody, Request: r}
					if r.URL.Path == "/media.ts" {
						resp.Body = io.NopCloser(strings.NewReader(string(makeValidTSPacket())))
						return resp, nil
					}
					n := calls.Add(1)
					t.Logf("opening %d after %s", n, time.Since(time.Unix(0, start.Load())))
					if n == 1 {
						switch code {
						case 0:
							return nil, syscall.ECONNREFUSED
						case -1:
							return nil, syscall.ECONNRESET
						case -2:
							return nil, &net.DNSError{Err: "temporarily unavailable", Name: "provider.invalid", IsTemporary: true}
						case -3:
							return nil, context.DeadlineExceeded
						case 200:
							resp.Body = io.NopCloser(strings.NewReader("Too many connections"))
						default:
							resp.StatusCode = code
						}
						return resp, nil
					}
					resp.Header.Set("Content-Type", "application/vnd.apple.mpegurl")
					resp.Body = io.NopCloser(strings.NewReader("#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\nmedia.ts\n"))
					return resp, nil
				})}
				s := testService(t, Options{HTTPClient: client})
				const raw = "http://provider.invalid/live"
				if _, err := s.ImportSource(t.Context(), Source{ID: "in", Name: "source", Playlist: "#EXTM3U\n#EXTINF:-1,News\n" + raw + "\n"}); err != nil {
					t.Fatal(err)
				}
				entry, err := s.sourceEntry(t.Context(), "in")
				if err != nil {
					t.Fatal(err)
				}
				entry.limit = limit
				s.setSourceEntry("in", entry)
				c := Channel{ID: "c", Name: "News", Number: "1", Kind: "iptv", Enabled: true, Screens: &ChannelScreens{NoSignal: "error"}, OwnerStreamSources: true, StreamSources: []StreamSource{{ID: "in", AuthSourceID: "in", URL: raw, Enabled: true}}}
				if _, err := s.SaveChannel(t.Context(), c); err != nil {
					t.Fatal(err)
				}
				start.Store(time.Now().UnixNano())
				_, err = s.Tune(t.Context(), &core.User{ID: 1}, c.ID, core.ClientCaps{})
				// On beta.1 these cases already made a second request.
				again := code == 509 || code == 200 || limit == 0 && (code == 429 || code >= 500 || code <= 0 && code != -3)
				// Only a capped direct tune gets extra openings.
				transient := limit > 0 && (code <= 0 || code >= 500 && code != 509)
				want := int32(1)
				if again || transient {
					want = 2
				}
				if calls.Load() != want || (err == nil) != (want == 2) {
					t.Errorf("openings %d, want %d, err %v", calls.Load(), want, err)
				}
				t.Logf("RESULT %d %d %d %v %s", limit, code, calls.Load(), err == nil, time.Since(time.Unix(0, start.Load())))
			})
		}
	}
}
