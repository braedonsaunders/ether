package newznab

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// The log says what kind of failure a release feed met, and nothing that the
// error's text holds.
func TestAFailedFeedSaysItsKind(t *testing.T) {
	answer := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}
	}
	gone := httptest.NewServer(answer(200, ""))
	gone.Close()
	for want, feed := range map[string]http.HandlerFunc{
		"error answer (HTTP 503)":             answer(503, "down"),
		"sign-in refused (HTTP 401)":          answer(401, "no"),
		"sign-in refused (indexer error 100)": answer(200, `<error code="100" description="Incorrect user credentials"/>`),
		"request limit reached (HTTP 429)":    answer(429, "slow down"),
		"answer not readable":                 answer(200, "<html><body>maintenance</body></html>"),
		"timed out":                           func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() },
		"connection failed":                   nil,
	} {
		t.Run(want, func(t *testing.T) {
			address := gone.URL
			if feed != nil {
				s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Query().Get("t") == "caps" {
						_, _ = w.Write([]byte(`<caps><searching><search available="yes"/></searching><categories><category id="2000"/><category id="5000"/></categories></caps>`))
						return
					}
					feed(w, r)
				}))
				defer s.Close()
				address = s.URL
			}
			options := Options{}
			if want == "timed out" {
				options.RequestTimeout = 200 * time.Millisecond
			}
			c := New(config.Indexer{ID: "one", Name: "Secret Name", URL: address, APIKey: "K3Y", Enabled: true}, nil, options)
			_, err := c.recent(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeFeed), 0, 100)
			if err == nil {
				t.Fatal("no failure")
			}
			got := FailureKind(err)
			if got != want {
				t.Errorf("kind %q for %v", got, err)
			}
			host, _, _ := net.SplitHostPort(strings.TrimPrefix(address, "http://"))
			for _, private := range []string{"Secret", "K3Y", host} {
				if strings.Contains(got, private) {
					t.Errorf("kind %q holds %q", got, private)
				}
			}
		})
	}
}
