package catalog

import (
	"maps"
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

	// For all of them: also what is for adults, what was matched to another title since,
	// and what only a list has shown.
	old, _ := core.AllocatedKey(core.KindShow, 7)
	listed := core.MovieKey(6)
	exec(`INSERT INTO catalog_identity_alias(old_key,canonical_key) VALUES(?,?)`, old, show)
	c.rememberListSummaries([]core.Title{{Key: listed, Type: core.TypeMovie, Title: "Tin Rider"}})
	exec(`UPDATE catalog_titles SET detail=1`)
	titles, shown, err := c.AllTitleNames(ctx, []core.RatingKey{old, show, anime, adult, listed, core.ShowKey(99)})
	if err != nil {
		t.Fatal(err)
	}
	names := map[core.RatingKey]string{}
	for _, title := range slices.Concat(titles, shown) {
		names[title.Key] = title.Title
	}
	if want := map[core.RatingKey]string{old: "Paper Lanterns", show: "Paper Lanterns", anime: "Hoshi", adult: "Paper Lanterns", listed: "Tin Rider"}; !maps.Equal(names, want) || len(titles) != len(want)-1 || len(shown) != 1 || shown[0].Key != listed {
		t.Errorf("%d titles, %d shown: %v, want %v", len(titles), len(shown), names, want)
	}
	// One whose details nobody has read is only shown, until they are: other names come with
	// them. The search words of one that a person made are read too.
	exec(`UPDATE catalog_titles SET detail=0,manual_search='tin rider 1080p' WHERE key=?`, film)
	if titles, shown, err = c.AllTitleNames(ctx, []core.RatingKey{film, show}); err != nil || len(titles) != 1 || titles[0].Key != show || len(shown) != 1 || shown[0].Key != film || shown[0].ManualSearch != "tin rider 1080p" {
		t.Errorf("without its details: %v %v %v", titles, shown, err)
	}
	exec(`UPDATE catalog_titles SET detail=1 WHERE key=?`, film)
	exec(`INSERT INTO catalog_alt_titles(key,title) VALUES(?,'Lampions')`, film)
	if titles, shown, err = c.AllTitleNames(ctx, []core.RatingKey{film}); err != nil || len(shown) != 0 || len(titles) != 1 || !slices.Equal(titles[0].AlternativeTitles, []string{"Lampions"}) {
		t.Errorf("with its details: %v %v %v", titles, shown, err)
	}
	if titles, shown, err = c.AllTitleNames(ctx, nil); err != nil || len(titles)+len(shown) != 0 {
		t.Errorf("of none: %v %v %v", titles, shown, err)
	}
}
