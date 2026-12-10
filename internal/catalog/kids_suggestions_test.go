package catalog

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
)

// Suggestions are popular titles with a kids genre and a known rating at or
// below the age group's, without the kids tag and without adult content.
func TestKidsSuggestionsFilter(t *testing.T) {
	c := largeCatalogue(t, 9) // movie i has popularity 9-i: key 1 is the most popular
	ctx := context.Background()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := c.db.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	movie := func(i int64, genre, rating string) core.RatingKey {
		key := core.MovieKey(i)
		exec(`UPDATE catalog_titles SET content_rating=?, content_rating_rank=? WHERE key=?`, rating, int(contentrating.LevelOf(rating)), int64(key))
		exec(`INSERT INTO catalog_genres(key,genre) VALUES(?,?)`, int64(key), genre)
		return key
	}
	familyPG := movie(1, "Family", "PG")
	animatedG := movie(2, "Animation", "G")
	teen := movie(3, "Family", "PG-13")
	movie(4, "Family", "") // unrated
	tagged := movie(5, "Family", "PG")
	movie(6, "Drama", "G") // not a kids genre
	adultWord := movie(7, "Animation", "PG")
	movie(8, "Family", "R") // above every age group
	adultFlag := movie(9, "Family", "G")
	exec(`INSERT INTO catalog_keywords(key,keyword) VALUES(?,?)`, int64(adultWord), contentrating.StrongAdultKeywords()[0])
	exec(`UPDATE catalog_titles SET adult=1 WHERE key=?`, int64(adultFlag))
	if err := c.SetTitleTags(ctx, tagged, []string{"kids"}); err != nil {
		t.Fatal(err)
	}
	// A show with TMDB's TV genre Kids.
	show := core.ShowKey(1)
	exec(`INSERT INTO catalog_titles(key,type,tmdb_id,title,sort_title,year,released_ts,popularity,browsable,adult,content_rating,content_rating_rank) VALUES(?,?,?,?,?,?,?,?,1,0,?,?)`,
		int64(show), "show", 9001, "Cartoon Hour", "Cartoon Hour", 2020, time.Now().Add(-48*time.Hour).Unix(), 5.0, "TV-Y", int(contentrating.LevelOf("TV-Y")))
	exec(`INSERT INTO catalog_genres(key,genre) VALUES(?,?)`, int64(show), "Kids")

	keys := func(q KidsSuggestionQuery) []core.RatingKey {
		t.Helper()
		page, err := c.KidsSuggestions(ctx, q)
		if err != nil {
			t.Fatalf("%+v: %v", q, err)
		}
		out := []core.RatingKey{}
		for _, item := range page.Items {
			out = append(out, item.Key)
		}
		return out
	}
	if got, want := keys(KidsSuggestionQuery{Type: core.TypeMovie, MaxRating: "PG", Tag: "kids"}), []core.RatingKey{familyPG, animatedG}; !slices.Equal(got, want) {
		t.Fatalf("ages 6-12 = %v, want %v (most popular first)", got, want)
	}
	if got, want := keys(KidsSuggestionQuery{Type: core.TypeMovie, MaxRating: "G", Tag: "kids"}), []core.RatingKey{animatedG}; !slices.Equal(got, want) {
		t.Fatalf("ages 2-5 = %v, want %v", got, want)
	}
	if got, want := keys(KidsSuggestionQuery{Type: core.TypeMovie, MaxRating: "PG-13", Tag: "Kids"}), []core.RatingKey{familyPG, animatedG, teen}; !slices.Equal(got, want) {
		t.Fatalf("ages 13-17 = %v, want %v", got, want)
	}
	if got, want := keys(KidsSuggestionQuery{Type: core.TypeShow, MaxRating: "G", Tag: "kids"}), []core.RatingKey{show}; !slices.Equal(got, want) {
		t.Fatalf("shows = %v, want %v", got, want)
	}
	// Paging, most popular first.
	page, err := c.KidsSuggestions(ctx, KidsSuggestionQuery{Type: core.TypeMovie, MaxRating: "PG-13", Tag: "kids", Offset: 1, Limit: 1})
	if err != nil || len(page.Items) != 1 || page.Items[0].Key != animatedG || page.Total != 3 {
		t.Fatalf("second page = %+v %v", page, err)
	}
	// Tagging a suggestion takes it off the list.
	if _, err := c.BulkTags(ctx, []core.RatingKey{familyPG}, []string{"kids"}, nil); err != nil {
		t.Fatal(err)
	}
	if got, want := keys(KidsSuggestionQuery{Type: core.TypeMovie, MaxRating: "PG", Tag: "kids"}), []core.RatingKey{animatedG}; !slices.Equal(got, want) {
		t.Fatalf("after tagging = %v, want %v", got, want)
	}
	for _, bad := range []KidsSuggestionQuery{
		{Type: core.TypeEpisode, MaxRating: "PG", Tag: "kids"},
		{Type: core.TypeMovie, MaxRating: "", Tag: "kids"},
		{Type: core.TypeMovie, MaxRating: "PG", Tag: " "},
		{Type: core.TypeMovie, MaxRating: "PG", Tag: "kids", Limit: MaxKidsSuggestions + 1},
		{Type: core.TypeMovie, MaxRating: "PG", Tag: "kids", Offset: -1},
	} {
		if _, err := c.KidsSuggestions(ctx, bad); err == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
}
