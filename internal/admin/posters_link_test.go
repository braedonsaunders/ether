package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/jpeg"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// A PostersPlus settings link is pasted as the server's address, the card is saved
// and a poster is asked for. asked is what the server gets, shown what the card
// reads afterwards. No key may come back in an answer, a log line or the file.
func TestPostersPlusSettingsLink(t *testing.T) {
	var poster bytes.Buffer
	if err := jpeg.Encode(&poster, image.NewRGBA(image.Rect(0, 0, 40, 60)), nil); err != nil {
		t.Fatal(err)
	}
	var got string
	standIn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.RequestURI()
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(poster.Bytes())
	}))
	defer standIn.Close()

	const (
		placeholders = "tmdb_id={tmdb_id?}&imdb_id={imdb_id?}&stremio_id={id}&type={type}&shape={shape}"
		style        = "vpcb=e0b84f&_gs=1&mw=lb:.8,rt:.2&sp=default2,-cult"
		film         = "imdb_id=tt0133093&tmdb_id=603&type=movie"
		services     = "mdblist_key=hidden-list&tmdb_key=hidden-tmdb"
	)
	link := "/poster?" + placeholders + "&" + style + "&tmdb_key=hidden-tmdb&mdblist_key=hidden-list&access_key=hidden%26access"
	saved := config.PosterAccount{Enabled: true, BaseURL: standIn.URL + link}
	for _, tc := range []struct {
		name         string
		before, card config.PosterAccount // before: saved earlier; card: typed over what the card then reads
		asked, shown string
		refused      bool
	}{
		{name: "the whole link", card: saved, asked: "/poster?" + style + "&access_key=hidden%26access&" + film + "&" + services, shown: "/poster?" + style},
		{name: "a copied poster", card: config.PosterAccount{BaseURL: standIn.URL + "/poster?tmdb_id=1396&type=tv&shape=landscape&debug=1&vpcb=1&pp_ts=17"}, asked: "/poster?vpcb=1&" + film, shown: "/poster?vpcb=1"},
		{name: "another style, same server", before: saved, card: config.PosterAccount{BaseURL: standIn.URL + "/poster?vpcb=1"}, asked: "/poster?vpcb=1&access_key=hidden%26access&" + film + "&" + services, shown: "/poster?vpcb=1"},
		{name: "a share link", before: saved, card: config.PosterAccount{BaseURL: "https://public.example/poster?" + placeholders + "&vpcb=2&share=1"}, asked: "/poster?vpcb=2&access_key=hidden%26access&" + film + "&" + services, shown: "/poster?vpcb=2"},
		{name: "another server", before: config.PosterAccount{BaseURL: "https://old.example/poster?tmdb_key=hidden-old"}, card: config.PosterAccount{BaseURL: standIn.URL + "/poster?vpcb=3"}, asked: "/poster?vpcb=3&" + film, shown: "/poster?vpcb=3"},
		{name: "the address alone", card: config.PosterAccount{BaseURL: standIn.URL + "/", APIKey: "hidden&access"}, asked: "/poster?access_key=hidden%26access&tmdb_id=603&type=movie", shown: "/"},
		{name: "a user name", card: config.PosterAccount{BaseURL: "https://me:hidden@posters.example/poster?vpcb=1&tmdb_key=hidden-tmdb"}, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got = ""
			dir := t.TempDir()
			store, err := config.Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			if err := store.Update(func(c *config.Config) error {
				c.SetupComplete, c.Plex.Token, c.Plex.Claimed = true, "owner-tok", true
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			var seen bytes.Buffer
			log := slog.New(slog.NewTextHandler(&seen, &slog.HandlerOptions{Level: slog.LevelDebug}))
			h := NewHandler(Deps{Config: store, Logger: log, IsOwnerToken: func(_ context.Context, tok string) bool { return tok == "owner-tok" }})
			call := func(method, path string, body any) *httptest.ResponseRecorder {
				raw, _ := json.Marshal(body)
				r := httptest.NewRequest(method, path, bytes.NewReader(raw))
				r.RemoteAddr = "192.168.1.50:49152"
				r.Header.Set("X-Plex-Token", "owner-tok")
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("X-Ether-Request", "1")
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				seen.Write(w.Body.Bytes())
				return w
			}
			read := func() config.PosterAccount {
				var answer struct{ Config config.Config }
				if err := json.Unmarshal(call(http.MethodGet, "/api/config", nil).Body.Bytes(), &answer); err != nil {
					t.Fatal(err)
				}
				return answer.Config.Posters.Accounts.PostersPlus
			}
			save := func(a config.PosterAccount) int {
				a.Enabled = true
				p := config.Posters{Version: 1, Source: "postersplus"}
				p.Accounts.PostersPlus = a
				return call(http.MethodPut, "/api/config/posters", p).Code
			}
			card := tc.card
			if tc.before.BaseURL != "" {
				if code := save(tc.before); code != http.StatusOK {
					t.Fatalf("the first save = %d: %s", code, seen.String())
				}
				card = read()
				card.BaseURL = tc.card.BaseURL
			}
			if code := save(card); (code != http.StatusOK) != tc.refused {
				t.Fatalf("save = %d: %s", code, seen.String())
			}
			if !tc.refused {
				if shown := read().BaseURL; shown != standIn.URL+tc.shown {
					t.Errorf("the card reads %q, want %q", shown, standIn.URL+tc.shown)
				}
				im := artwork.NewImages(artwork.ImagesOptions{Logger: log, Posters: func() config.Posters { return store.Get().Posters }})
				title := &core.Title{Type: core.TypeMovie, IDs: core.IDs{TMDB: 603, IMDB: "tt0133093"}}
				if _, _, err := im.GetPoster(t.Context(), title, "", 40); err != nil {
					t.Error(err)
				}
				if got != tc.asked {
					t.Errorf("the server was asked\n%s\nwant\n%s", got, tc.asked)
				}
			}
			file, err := os.ReadFile(store.Path())
			if err != nil {
				t.Fatal(err)
			}
			if all := seen.String() + string(file); strings.Contains(all, "hidden") {
				t.Errorf("a key came back: %s", all)
			}
		})
	}
}
