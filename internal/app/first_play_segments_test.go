package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/markers"
)

// An app reads the segments once, right after PlaybackInfo. On a title nobody
// has played, that read waits for TheIntroDB. An opened page may ask before Play does;
// Play joins that question, and nobody asks twice.
func TestFirstPlaySegmentsWaitForTheIntroDB(t *testing.T) {
	for product, waitsForPage := range map[string]bool{"Infuse-Direct": false, "Jellyfin Android": true} {
		t.Run(product, func(t *testing.T) {
			var asked atomic.Int32
			arrived, played := make(chan struct{}, 10), make(chan struct{})
			introDB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				asked.Add(1)
				arrived <- struct{}{}
				<-played
				_, _ = io.WriteString(w, `{"credits":[{"start_ms":100,"end_ms":null}]}`)
			}))
			defer introDB.Close()
			answer := sync.OnceFunc(func() { close(played) })
			defer answer()
			automaticSubtitleBrokerFlow(t, "jellyfin", automaticSubtitleFixture{mounted: func(ctx context.Context, a *App, viewer *core.Viewer, item core.RatingKey, _ func() (int32, int32)) {
				// The server's own client gives a question up after two seconds, and asks anew
				// with the next one. The answer is held back here until Play has come.
				a.markers = markers.New(markers.Options{DB: a.db, Enabled: true, BaseURL: introDB.URL, HTTPClient: introDB.Client()})
				defer a.markers.Close()
				c := newMountedClient(ctx, t, a, viewer, "jellyfin", product)
				id := ids.RatingKeyGUID(item)
				segments := func() []string {
					t.Helper()
					var doc struct{ Items []struct{ Type string } }
					if err := json.Unmarshal([]byte(c.call(http.MethodGet, "/MediaSegments/"+id, "")), &doc); err != nil {
						t.Fatal(err)
					}
					kinds := []string{}
					for _, segment := range doc.Items {
						kinds = append(kinds, segment.Type)
					}
					return kinds
				}
				c.call(http.MethodGet, "/Items/"+id, "")
				if waitsForPage {
					<-arrived // the page's question is on its way when Play begins
				}
				c.call(http.MethodPost, "/Items/"+id+"/PlaybackInfo", `{"IsPlayback":true}`)
				answer()
				if got := segments(); len(got) != 1 || got[0] != "Outro" {
					time.Sleep(time.Second)
					t.Fatalf("first read: %v, a second later: %v, TheIntroDB asked %d times", got, segments(), asked.Load())
				}
				if got := segments(); len(got) != 1 || asked.Load() != 1 {
					t.Fatalf("second read: %v, TheIntroDB asked %d times", got, asked.Load())
				}
			}})
		})
	}
}
