package newznab

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// A season search ends with the first query that finds something. Only one
// that finds nothing asks every query, once: the next Keep search for the
// season asks nothing, whichever episode it is for.
func TestKeepSeasonRequests(t *testing.T) {
	const caps = `<caps><limits max="100" default="100"/><searching><search available="yes" supportedParams="q"/><tv-search available="yes" supportedParams="q,season,ep,tvdbid,tmdbid,imdbid"/></searching><categories><category id="5000" name="TV"><subcat id="5040" name="HD"/></category></categories></caps>`
	const item = `<item><title>Paper.Lanterns.S02.1080p.WEB-DL.H264-GRP</title><guid>g1</guid><link>https://index.invalid/1</link><enclosure url="https://index.invalid/1" length="1000000000" type="application/x-bittorrent"/><torznab:attr name="infohash" value="aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"/></item>`
	for _, tc := range []struct {
		name, protocol, original string
		finds                    func(r *http.Request) bool
		most                     int
	}{
		{"by id", "torrent", "", func(r *http.Request) bool { return r.URL.Query().Get("tvdbid") != "" }, 1},
		{"by id, usenet", "", "", func(r *http.Request) bool { return r.URL.Query().Get("tvdbid") != "" }, 1},
		{"by name", "torrent", "", func(r *http.Request) bool { return r.URL.Query().Get("q") != "" }, 7},
		{"nothing", "torrent", "", func(*http.Request) bool { return false }, 11},
		{"nothing, two titles", "torrent", "Papierlaternen", func(*http.Request) bool { return false }, 15},
		{"nothing, usenet", "", "", func(*http.Request) bool { return false }, 11},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var asked []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/xml")
				q := r.URL.Query()
				if q.Get("t") == "caps" {
					fmt.Fprint(w, caps)
					return
				}
				asked = append(asked, r.URL.RawQuery)
				if q.Get("ep") != "" {
					t.Errorf("asked for one episode: %s", r.URL.RawQuery)
				}
				rows := ""
				if tc.finds(r) {
					rows = item
				}
				fmt.Fprint(w, `<rss xmlns:torznab="http://torznab.com/schemas/2015/feed"><channel>`+rows+`</channel></rss>`)
			}))
			defer srv.Close()
			cfg := testConfig(srv.URL)
			cfg.Protocol = tc.protocol
			c := New(cfg, nil, Options{HTTPClient: srv.Client()})
			ctx := core.WithIndexerPurpose(core.WithKeptBackground(t.Context()), core.IndexerPurposeKeep)
			season := core.SearchRequest{Type: core.TypeEpisode, IDs: core.IDs{TVDB: 7, TMDB: 8, IMDB: "tt0000009"}, Title: "Paper Lanterns", OriginalTitle: tc.original, Season: 2}
			if _, err := c.Search(ctx, season); err != nil {
				t.Fatal(err)
			}
			if len(asked) == 0 || len(asked) > tc.most {
				t.Errorf("%d requests, at most %d expected:\n%s", len(asked), tc.most, strings.Join(asked, "\n"))
			}
			asked = nil
			if _, err := c.Search(ctx, season); err != nil || len(asked) != 0 {
				t.Errorf("a second search sent %v, %v", asked, err)
			}
		})
	}
}
