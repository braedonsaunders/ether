package keep

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// An item's name is of a title by any name of that, whatever a release puts around it. A
// film's year may differ by one, and what is in doubt counts.
func TestLookedForByName(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx := t.Context()
	stored := map[core.RatingKey]core.Title{
		core.MovieKey(1): {Type: core.TypeMovie, Title: "Glass Harbour", OriginalTitle: "Hafen aus Glas", AlternativeTitles: []string{"Port de verre"}, Year: 2011},
		core.MovieKey(2): {Type: core.TypeMovie, Title: "Tin Rider 2061", Year: 2014},
		core.MovieKey(3): {Type: core.TypeMovie, Title: "Undated Kestrel"},
		core.MovieKey(7): {Type: core.TypeMovie, Title: "Paper Comet 1987", Year: 2014},
		core.ShowKey(4):  {Type: core.TypeShow, Title: "Copper & Moss", Year: 2003},
		core.ShowKey(5):  {Type: core.TypeShow, Title: "Hoshi no Mori", Year: 2015},
	}
	known, loaded, reads := true, 0, 0
	l := &LookedFor{Store: s, NameKey: func(name string) string { return name },
		Titles: func(_ context.Context, keys []core.RatingKey) (out []core.Title, _ error) {
			reads++
			for _, key := range keys {
				if title, ok := stored[key]; ok && key != core.MovieKey(3) {
					title.Key = key
					out = append(out, title)
				}
			}
			return out, nil
		},
		// The feeds have no use for the third one, and nobody knows the ninth.
		Stored: func(_ context.Context, key core.RatingKey) (*core.Title, error) {
			if title, ok := stored[key]; ok {
				title.Key = core.MovieKey(33)
				return &title, nil
			}
			return nil, core.ErrNotFound
		},
		Anime: func(*core.Title) ([]string, bool) { return []string{"Forest of Stars"}, known },
		Load:  func(*core.Title) { loaded++ },
	}
	for _, name := range []string{"Glass.Harbour.2011.1080p", "x"} {
		if got, err := l.Of(ctx, []string{name}); err != nil || got[0] || reads != 0 {
			t.Errorf("nothing is kept: %v %v, %d reads", got, err, reads)
		}
	}
	anime := stored[core.ShowKey(5)]
	anime.Genres, anime.Language = []string{"Animation"}, "ja"
	if !anime.IsAnime() {
		t.Fatal("not an anime")
	}
	stored[core.ShowKey(5)] = anime
	for _, key := range []core.RatingKey{core.MovieKey(1), core.MovieKey(2), core.MovieKey(3), core.MovieKey(7), core.EpisodeKey(4, 2, 1), core.EpisodeKey(5, 1, 1), core.MovieKey(9)} {
		must(s.Add(ctx, Keep{TitleKey: key}, owner))
	}
	must(db.ExecContext(ctx, `INSERT INTO keep_imports(source,item,title_key,by_id,step,detail,created_at) VALUES('s',1,?,1,?,?,0)`, core.MovieKey(8), ImportMissing,
		string(must(json.Marshal(ImportTitle{Name: "Lowland Signal", Year: 1988, Copies: []ImportCopy{{Name: "lls-xv1d", From: []string{`D:\get\odd-folder-77\a.mkv`}}}})))))
	known = false
	if _, err := l.Of(ctx, []string{"a"}); !errors.Is(err, ErrNamesUnread) || loaded != 1 {
		t.Errorf("an anime whose names are not known: %v, loaded %d times", err, loaded)
	}
	known = true
	cases := []struct {
		name string
		want bool
	}{
		{"Glass.Harbour.2011.1080p.BluRay.x264-GRP", true}, {"Glass.Harbour.2012.1080p", true}, {"Glass.Harbour.2010.1080p", true}, {"Glass.Harbour.1080p.WEB", true},
		{"Glass.Harbour.2013.1080p", false}, {"Glass.Harbour.1975.DVDRip", false}, {"Glass Harbour", true}, {"Glass.Harbour.Two.2011.1080p", false},
		{"Hafen.aus.Glas.2011.German.1080p", true}, {"[Grp] Port de verre (2011) [1080p].mkv", true},
		{"Tin.Rider.2061.2014.2160p", true}, {"Tin.Rider.2061.1080p", true}, {"Tin.Rider.2014.2160p", false},
		{"Paper.Comet.1987.1080p", true}, {"Paper.Comet.1987.2014.1080p", true}, {"Paper.Comet.2014.1080p", false},
		{"Undated.Kestrel.1955.1080p", true},
		{"Copper.and.Moss.S01E02.1080p", true}, {"Copper & Moss Season 1-4 Complete", true}, {"Copper.and.Moss.2021.S01", true},
		{"Hoshi no Mori - 07 [1080p]", true}, {"[Grp] Forest of Stars - 07 [1080p].mkv", true},
		{"Lowland.Signal.1989.1080p", true}, {"Lowland.Signal.1995.1080p", false}, {"lls-xv1d", true}, {"odd-folder-77", true},
		{"", true}, {"9f8a7b6c5d4e3f2a1b0c", true}, {"S01E02.mkv", true},
		{"Another.Thing.2011.1080p", false}, {"Another.Thing.S01E01.1080p", false},
	}
	names := make([]string, len(cases))
	for i, tc := range cases {
		names[i] = tc.name
	}
	got := must(l.Of(ctx, names))
	for i, tc := range cases {
		if got[i] != tc.want {
			t.Errorf("%q: %t, want %t", tc.name, got[i], tc.want)
		}
	}
	// One by one the names are not read again, and a title that comes since is.
	n := reads
	if got := must(l.Of(ctx, []string{"Glass.Harbour.2011.1080p"})); !got[0] || reads != n {
		t.Errorf("alone: %v, %d more reads", got, reads-n)
	}
	stored[core.MovieKey(6)] = core.Title{Type: core.TypeMovie, Title: "Another Thing", Year: 2011}
	must(s.Add(ctx, Keep{TitleKey: core.MovieKey(6)}, owner))
	if got := must(l.Of(ctx, []string{"Another.Thing.2011.1080p"})); !got[0] || reads != n+1 {
		t.Errorf("kept since: %v, %d more reads", got, reads-n)
	}
	must(db.ExecContext(ctx, `DELETE FROM keep_titles`))
	must(db.ExecContext(ctx, `DELETE FROM keep_imports`))
	if got := must(l.Of(ctx, names)); slices.Contains(got, true) {
		t.Errorf("nothing is kept any more: %v", got)
	}
}
