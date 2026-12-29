package newznab

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// A season search ends with the first query that finds something. Only one
// that finds nothing asks every query, once: three by ID, four for each title
// the show is searched by (a Usenet indexer two), and up to four that find out
// which categories the source has. The next Keep search for the season asks nothing, whichever
// episode it is for.
func TestKeepSeasonRequests(t *testing.T) {
	const tv, anime = `<category id="5000" name="TV"><subcat id="5040" name="HD"/></category>`, `<category id="5070" name="Anime"/>`
	const caps = `<caps><limits max="100" default="100"/><searching><search available="yes" supportedParams="q"/><tv-search available="yes" supportedParams="q,season,ep,tvdbid,tmdbid,imdbid"/></searching><categories>%s</categories></caps>`
	const item = `<item><title>Paper.Lanterns.S02.1080p.WEB-DL.H264-GRP</title><guid>g1</guid><link>https://index.invalid/1</link><enclosure url="https://index.invalid/1" length="1000000000" type="application/x-bittorrent"/><torznab:attr name="infohash" value="aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"/></item>`
	byID := func(q url.Values) bool { return q.Get("tvdbid") != "" }
	byName := func(q url.Values) bool { return q.Get("q") != "" }
	asPack := func(q url.Values) bool { return strings.HasSuffix(q.Get("q"), "Complete") }
	nothing := func(url.Values) bool { return false }
	for _, tc := range []struct {
		name, protocol, categories string
		original, english          string
		anime                      bool
		finds                      func(url.Values) bool
		asks                       int
	}{
		{"by id", "torrent", tv, "", "", false, byID, 1},
		{"by id, usenet", "", tv, "", "", false, byID, 1},
		{"by name", "torrent", tv, "", "", false, byName, 5},
		{"by a pack's name", "torrent", tv, "", "", false, asPack, 7},
		{"nothing", "torrent", tv, "", "", false, nothing, 11},
		{"nothing, two titles", "torrent", tv, "Papierlaternen", "", false, nothing, 15},
		{"nothing, three titles", "torrent", tv, "Papierlaternen", "Lantern Street", false, nothing, 19},
		{"nothing, usenet", "", tv, "", "", false, nothing, 9},
		{"anime by id", "torrent", anime, "", "", true, byID, 1},
		{"anime, nothing", "torrent", anime, "", "", true, nothing, 7},
		{"no anime, only anime listed", "torrent", anime, "", "", false, byID, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var asked []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/xml")
				q := r.URL.Query()
				if q.Get("t") == "caps" {
					fmt.Fprintf(w, caps, tc.categories)
					return
				}
				asked = append(asked, r.URL.RawQuery)
				if q.Get("ep") != "" {
					t.Errorf("asked for one episode: %s", r.URL.RawQuery)
				}
				rows := ""
				if tc.finds(q) {
					rows = item
				}
				fmt.Fprint(w, `<rss xmlns:torznab="http://torznab.com/schemas/2015/feed"><channel>`+rows+`</channel></rss>`)
			}))
			defer srv.Close()
			cfg := testConfig(srv.URL)
			cfg.Protocol = tc.protocol
			c := New(cfg, nil, Options{HTTPClient: srv.Client()})
			ctx := core.WithIndexerPurpose(core.WithKeptBackground(t.Context()), core.IndexerPurposeKeep)
			season := core.SearchRequest{Type: core.TypeEpisode, IDs: core.IDs{TVDB: 7, TMDB: 8, IMDB: "tt0000009"}, Title: "Paper Lanterns", OriginalTitle: tc.original, EnglishTitle: tc.english, Season: 2, Anime: tc.anime}
			if tc.anime || tc.asks == 0 {
				if _, err := c.Caps(ctx); err != nil { // known before, as after any search
					t.Fatal(err)
				}
			}
			if _, err := c.Search(ctx, season); err != nil {
				t.Fatal(err)
			}
			if len(asked) != tc.asks {
				t.Errorf("%d requests, %d expected:\n%s", len(asked), tc.asks, strings.Join(asked, "\n"))
			}
			asked = nil
			if _, err := c.Search(ctx, season); err != nil || len(asked) != 0 {
				t.Errorf("a second search sent %v, %v", asked, err)
			}
		})
	}
}
