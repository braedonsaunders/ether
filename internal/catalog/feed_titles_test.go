package catalog

import (
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The names, the IDs and what makes an anime are read for films and shows at once.
func TestFeedTitles(t *testing.T) {
	ctx := t.Context()
	c, err := New(store.OpenTest(t), nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := c.db.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	show, anime, film, adult := core.ShowKey(1), core.ShowKey(3), core.MovieKey(4), core.MovieKey(5)
	add := `INSERT INTO catalog_titles(key,type,tmdb_id,imdb,tvdb,show_key,title,original_title,english_title,year,language,adult) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`
	exec(add, show, "show", 1, "tt1", 11, 0, "Paper Lanterns", "Lampions", "", 2020, "fr", 0)
	exec(add, anime, "show", 3, "", 0, 0, "Hoshi", "Hoshi", "Star Town", 2015, "ja", 0)
	exec(add, film, "movie", 4, "", 0, 0, "Paper Lanterns", "", "", 2019, "en", 0)
	exec(add, adult, "movie", 5, "", 0, 0, "Paper Lanterns", "", "", 2019, "en", 1)
	exec(`INSERT INTO catalog_alt_titles(key,title) VALUES(?,'Lanterns of Paper'),(?,'A Paper Lantern')`, show, show)
	exec(`INSERT INTO catalog_genres(key,genre) VALUES(?,'Animation')`, anime)

	titles, err := c.FeedTitles(ctx, []core.RatingKey{show, anime, film, adult, show, core.ShowKey(99)})
	if err != nil {
		t.Fatal(err)
	}
	got := map[core.RatingKey]core.Title{}
	for _, title := range titles {
		got[title.Key] = title
	}
	if s := got[show]; len(titles) != 3 || s.Type != core.TypeShow || s.IDs != (core.IDs{TMDB: 1, IMDB: "tt1", TVDB: 11}) || s.OriginalTitle != "Lampions" || s.Year != 2020 ||
		!slices.Equal(s.AlternativeTitles, []string{"A Paper Lantern", "Lanterns of Paper"}) || s.IsAnime() {
		t.Errorf("%d titles, the show is %+v", len(titles), s)
	}
	if a := got[anime]; !a.IsAnime() || a.EnglishTitle != "Star Town" || a.EpisodeOrder.Normalized() != tmdbAired {
		t.Errorf("the anime is %+v", a)
	}
}
