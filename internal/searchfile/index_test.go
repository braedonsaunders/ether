package searchfile

import (
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"unicode"
)

var testLanguage = Language{
	Person: func(name string) string { return Whole + strings.ReplaceAll(name, " ", "") + " " + name },

	Form:     "test",
	Article:  func(w string) bool { return w == "the" || w == "a" },
	Unspaced: func(r rune) bool { return unicode.Is(unicode.Han, r) },
}

// library is the model the index is compared with.
type library struct {
	titles map[int64]Title
	series map[int64]string
}

func (l library) match(want func(document string) bool, own bool) (keys []int64) {
	for key, t := range l.titles {
		n, names := kept(t)
		if own {
			names = names[:n]
		}
		if slices.ContainsFunc(names, func(name string) bool { return want(testLanguage.document(name, false)) }) {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	return keys
}

func hasToken(token string, beginning bool) func(string) bool {
	return func(document string) bool {
		return slices.ContainsFunc(strings.Fields(document), func(t string) bool {
			return t == token || beginning && strings.HasPrefix(t, token)
		})
	}
}

func (l library) check(t *testing.T, ix *Index) {
	t.Helper()
	ctx := t.Context()
	s := ix.Snapshot()
	if got, want := s.keys, slices.Sorted(maps.Keys(l.titles)); !slices.Equal(got, want) {
		t.Fatalf("keys %v, want %v", got, want)
	}
	counts := map[string]int{}
	for key, title := range l.titles {
		ord, _ := s.Find(key)
		if s.Kind(ord) != title.Kind || s.Year(ord) != title.Year || s.Rank(ord) != title.Rank || s.Series(ord) != title.Series || s.Rating(ord) != title.Rating || s.Popularity(ord) != PopularityOf(title.Popularity) {
			t.Fatalf("title %d is kept as kind %d, year %d, rank %d, series %d; want %+v", key, s.Kind(ord), s.Year(ord), s.Rank(ord), s.Series(ord), title)
		}
		_, names := kept(title)
		for _, name := range names {
			countWords(counts, testLanguage.document(name, false), 1)
		}
	}
	keysOf := func(set []uint32) (keys []int64) {
		for _, ord := range set {
			keys = append(keys, s.Key(ord))
		}
		return keys
	}
	for _, token := range []string{"the", "t", "pin", "pine", Whole + "thepine", Whole + "the", Short + "pine", "house", "2", "戦", Part + "戦士", Part + "士"} {
		for _, beginning := range []bool{false, true} {
			for _, own := range []bool{false, true} {
				set, err := ix.Match(ctx, s, Token(token, beginning), own)
				if err != nil {
					t.Fatal(err)
				}
				if got, want := keysOf(set), l.match(hasToken(token, beginning), own); !slices.Equal(got, want) {
					t.Fatalf("%q beginning %v own %v: %v, want %v", token, beginning, own, got, want)
				}
			}
		}
	}
	both, err := ix.Match(ctx, s, All(Token("pine", false), Any(Token("ho", true), Token("river", false))), false)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := keysOf(both), l.match(func(d string) bool {
		return hasToken("pine", false)(d) && (hasToken("ho", true)(d) || hasToken("river", false)(d))
	}, false); !slices.Equal(got, want) {
		t.Fatalf("one name with both words: %v, want %v", got, want)
	}
	var words []string
	for word, n := range counts {
		if n > 0 {
			words = append(words, word)
		}
		if got := s.NamesWith(word); got != int64(n) {
			t.Fatalf("%q is in %d names, want %d", word, got, n)
		}
	}
	slices.Sort(words)
	var got []string
	for i := range s.words.len() {
		got = append(got, s.words.word(i))
	}
	if !slices.Equal(got, words) {
		t.Fatalf("words %q, want %q", got, words)
	}
	films, err := ix.MatchSeries(ctx, s, Token(Series+"pine", true))
	if err != nil {
		t.Fatal(err)
	}
	var want []int64
	for key, title := range l.titles {
		if title.Kind == Movie && title.Series != 0 && hasToken(Series+"pine", true)(testLanguage.document(l.series[title.Series], true)) {
			want = append(want, key)
		}
	}
	slices.Sort(want)
	if got := keysOf(films); !slices.Equal(got, want) {
		t.Fatalf("films of a series %v, want %v", got, want)
	}
}

func randomTitle(rng *rand.Rand, key int64) Title {
	name := func() string {
		words := []string{"the", "pine", "house", "river", "戦士", "a", "2", "pines", "theatre"}
		out := make([]string, 1+rng.IntN(3))
		for i := range out {
			out[i] = words[rng.IntN(len(words))]
		}
		return strings.Join(out, " ")
	}
	t := Title{Key: key, Kind: Kind(1 << rng.IntN(4)), Year: 1950 + rng.IntN(80), Rank: rng.IntN(150), Rating: rng.IntN(7), Popularity: rng.Float64() * 900, Own: []string{name(), name()}}
	for range rng.IntN(4) {
		t.Other = append(t.Other, name())
	}
	if t.Kind == Movie {
		t.Series = int64(rng.IntN(4))
	}
	return t
}

func (l library) fill(t *testing.T, ix *Index) {
	t.Helper()
	keys := slices.Sorted(maps.Keys(l.titles))
	if err := ix.Fill(t.Context(), State{Word: 1, Next: 2, Applied: 7}, l.series, func(_ context.Context, after int64) ([]Title, error) {
		var out []Title
		for _, key := range keys {
			if key > after && len(out) < 30 {
				out = append(out, l.titles[key])
			}
		}
		return out, nil
	}, nil, nil); err != nil {
		t.Fatal(err)
	}
}

// Whatever happens to the titles, the file and the memory hold what a new file
// would, also after it was closed and opened again.
func TestIndexHoldsWhatTheLibraryHolds(t *testing.T) {
	folder := "with space?#%"
	if runtime.GOOS == "windows" {
		folder = "with space#%" // no name there may hold a question mark
	}
	for _, path := range []string{"", filepath.Join(t.TempDir(), folder, "search.db")} {
		rng := rand.New(rand.NewPCG(3, 11))
		l := library{titles: map[int64]Title{}, series: map[int64]string{1: "the pine", 2: "pine river", 3: "house"}}
		for range 100 {
			key := int64(rng.IntN(400)) + 1_000_000_000_000_000*int64(1+rng.IntN(4))
			l.titles[key] = randomTitle(rng, key)
		}
		ix, err := Open(t.Context(), path, testLanguage)
		if err != nil {
			t.Fatal(err)
		}
		l.fill(t, ix)
		l.check(t, ix)
		unsaved := map[int64]Title{} // changed since the numbers were saved
		for round := range 40 {
			b := Batch{Applied: int64(10 + round)}
			keys := slices.Sorted(maps.Keys(l.titles))
			for range rng.IntN(12) {
				key := keys[rng.IntN(len(keys))]
				if rng.IntN(3) == 0 {
					key = int64(rng.IntN(400)) + 1_000_000_000_000_000*int64(1+rng.IntN(4))
				}
				if slices.ContainsFunc(b.Titles, func(t Title) bool { return t.Key == key }) {
					continue
				}
				title := randomTitle(rng, key)
				switch rng.IntN(4) {
				case 0:
					title = Title{Key: key}
					delete(l.titles, key)
				case 1:
					if had, ok := l.titles[key]; ok {
						had.Rank = rng.IntN(150)
						title = had
					}
					l.titles[key] = title
				default:
					l.titles[key] = title
				}
				b.Titles = append(b.Titles, title)
			}
			if rng.IntN(3) == 0 {
				id := int64(1 + rng.IntN(3))
				l.series[id] = []string{"", "pine", "the pine house", "river"}[rng.IntN(4)]
				b.Series = map[int64]string{id: l.series[id]}
			}
			for _, title := range b.Titles {
				unsaved[title.Key] = title
			}
			if err := ix.Apply(t.Context(), b); err != nil {
				t.Fatal(err)
			}
			l.check(t, ix)
			if path != "" && round%5 == 2 {
				// The server ends without saving: the numbers are those of
				// before, and the changes since then are read again.
				if err := ix.Close(); err != nil {
					t.Fatal(err)
				}
				if ix, err = Open(t.Context(), path, testLanguage); err != nil {
					t.Fatal(err)
				}
				if err := ix.LoadMemory(t.Context()); err != nil {
					t.Fatal(err)
				}
				again := Batch{Applied: b.Applied}
				for _, title := range unsaved {
					again.Titles = append(again.Titles, title)
				}
				if err := ix.Apply(t.Context(), again); err != nil {
					t.Fatal(err)
				}
				l.check(t, ix)
			}
			if path != "" && round%6 == 5 {
				clear(unsaved)
				if at, err := ix.SaveMemory(t.Context()); err != nil || at != b.Applied {
					t.Fatal(at, err)
				}
				if err := ix.Close(); err != nil {
					t.Fatal(err)
				}
				if ix, err = Open(t.Context(), path, testLanguage); err != nil {
					t.Fatal(err)
				}
				if s := ix.State(); s != (State{Ready: true, Word: 1, Next: 2, Since: 7, Applied: b.Applied, Saved: b.Applied}) {
					t.Fatalf("state after opening again: %+v", s)
				}
				if err := ix.LoadMemory(t.Context()); err != nil {
					t.Fatal(err)
				}
				l.check(t, ix)
			}
		}
		if err := ix.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// A changed popularity writes no name.
func TestPopularityWritesNoName(t *testing.T) {
	ix, err := Open(t.Context(), "", testLanguage)
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	title := Title{Key: 9, Kind: Movie, Rank: 5, Own: []string{"the pine"}}
	library{titles: map[int64]Title{9: title}}.fill(t, ix)
	names := func() (n int) {
		if err := ix.db.QueryRow(`SELECT COALESCE(SUM(length(block)),0)*1000+COUNT(*) FROM names_data`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := names()
	title.Rank = 90
	if err := ix.Apply(t.Context(), Batch{Titles: []Title{title}}); err != nil {
		t.Fatal(err)
	}
	if after := names(); after != before {
		t.Fatalf("the name table went from %d to %d", before, after)
	}
	if ord, ok := ix.Snapshot().Find(9); !ok || ix.Snapshot().Rank(ord) != 90 {
		t.Fatal("the new popularity is not in memory")
	}
}

// A file that was not filled to its end, that is damaged or of another form is
// made new.
func TestUselessFileIsMadeNew(t *testing.T) {
	for name, spoil := range map[string]func(t *testing.T, path string){
		"damaged": func(t *testing.T, path string) {
			if err := os.WriteFile(path, []byte(strings.Repeat("not a database ", 2000)), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"another form": func(t *testing.T, path string) {
			ix, err := Open(t.Context(), path, testLanguage)
			if err != nil {
				t.Fatal(err)
			}
			defer ix.Close()
			if _, err := ix.db.Exec(`UPDATE form SET version='0'`); err != nil {
				t.Fatal(err)
			}
		},
		"empty": func(t *testing.T, path string) {
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"without its tables": func(t *testing.T, path string) {
			ix, err := Open(t.Context(), path, testLanguage)
			if err != nil {
				t.Fatal(err)
			}
			defer ix.Close()
			if _, err := ix.db.Exec(`DROP TABLE form; DROP TABLE titles`); err != nil {
				t.Fatal(err)
			}
		},
		"cut short": func(t *testing.T, path string) {
			if err := os.Truncate(path, 12288); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "search.db")
			ix, err := Open(t.Context(), path, testLanguage)
			if err != nil {
				t.Fatal(err)
			}
			titles := map[int64]Title{}
			for key := range int64(300) {
				titles[key+1] = Title{Key: key + 1, Kind: Movie, Own: []string{fmt.Sprintf("the pine %d", key)}}
			}
			library{titles: titles}.fill(t, ix)
			if err := ix.Close(); err != nil {
				t.Fatal(err)
			}
			spoil(t, path)
			if ix, err = Open(t.Context(), path, testLanguage); err != nil {
				t.Fatal(err)
			}
			defer ix.Close()
			if ix.State().Ready {
				t.Fatal("a useless file says it is ready")
			}
		})
	}
}

func TestNearestWordsComeFirst(t *testing.T) {
	ix, err := Open(t.Context(), "", testLanguage)
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	titles := map[int64]Title{}
	for i, name := range []string{"heat", "heart", "heart", "hear", "beat", "wheat field"} {
		titles[int64(i+1)] = Title{Key: int64(i + 1), Kind: Movie, Own: []string{name}}
	}
	library{titles: titles}.fill(t, ix)
	got := ix.Snapshot().Near("heatt", 2, 3, func(word string) (int, bool) {
		d := map[string]int{"heat": 1, "heart": 1, "beat": 2, "hear": 2}[word]
		return d, d > 0
	})
	if fmt.Sprint(got) != "[{heart 2 1} {heat 1 1} {beat 1 2}]" {
		t.Fatal(got)
	}
}

// A file that cannot be opened for a reason that will pass is left alone.
func TestAGoodFileIsKept(t *testing.T) {
	path := filepath.Join(t.TempDir(), "search.db")
	ix, err := Open(t.Context(), path, testLanguage)
	if err != nil {
		t.Fatal(err)
	}
	library{titles: map[int64]Title{1: {Key: 1, Kind: Movie, Own: []string{"pine"}}}}.fill(t, ix)
	if err := ix.Close(); err != nil {
		t.Fatal(err)
	}
	stopped, stop := context.WithCancel(t.Context())
	stop()
	if ix, err := Open(stopped, path, testLanguage); err == nil {
		_ = ix.Close()
		t.Fatal("a server that is stopping opened the file")
	}
	if ix, err = Open(t.Context(), path, testLanguage); err != nil || !ix.State().Ready {
		t.Fatal("the file is gone", err)
	}
	_ = ix.Close()
}

// A changed popularity shares all other numbers with the state before.
func TestNumbersThatStayAreShared(t *testing.T) {
	s := emptySnapshot().with([]Title{{Key: 1, Kind: Movie, Year: 1990, Rank: 4}, {Key: 2, Kind: Show, Year: 1991, Rank: 5}}, emptySnapshot().words, true)
	after := s.with([]Title{{Key: 2, Kind: Show, Year: 1991, Rank: 50}}, s.words, false)
	if &after.keys[0] != &s.keys[0] || &after.year[0] != &s.year[0] || &after.kind[0] != &s.kind[0] || &after.series[0] != &s.series[0] {
		t.Error("numbers that did not change were copied")
	}
	if s.rank[1] != 5 || after.rank[1] != 50 || after.names != s.names {
		t.Error("the state before changed")
	}
}

// A new file answers before it is full: with the first titles, and with all films and
// shows before it takes the episodes.
func TestNewFileAnswersWhileItIsFilled(t *testing.T) {
	ix, err := Open(t.Context(), filepath.Join(t.TempDir(), "search.db"), testLanguage)
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	const roots, all = showFirst + 5000, showFirst + 9000
	var seen []int
	if err := ix.Fill(t.Context(), State{Word: 1, Next: 2, Applied: 7}, nil, func(_ context.Context, after int64) ([]Title, error) {
		var out []Title
		for key := max(after, 0) + 1; key <= all && len(out) < 2000 && (key <= roots || after >= roots); key++ {
			title := Title{Key: key, Kind: Movie, Own: []string{"pine house"}}
			if key > roots {
				title.Kind = Episode
			}
			out = append(out, title)
		}
		return out, nil
	}, nil, func() {
		s := ix.Snapshot()
		set, err := ix.Match(t.Context(), s, Token("pine", false), false)
		if err != nil || len(set) != s.Len() || s.NamesWith("house") != int64(s.Len()) {
			t.Errorf("of %d titles %d are found, %v", s.Len(), len(set), err)
		}
		seen = append(seen, s.Len())
	}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(seen, []int{showFirst, roots}) || ix.Snapshot().Len() != all {
		t.Errorf("it answered with %v titles, and has %d", seen, ix.Snapshot().Len())
	}
}

// A higher popularity is never less, and one a little higher already more.
func TestPopularityKeepsItsOrder(t *testing.T) {
	last := -1
	for p := 0.0001; p < 100_000; p *= 1.001 {
		if n := PopularityOf(p); n <= last {
			t.Fatalf("%v is %d, a lower one %d", p, n, last)
		} else {
			last = n
		}
	}
	if PopularityOf(0) != 0 || PopularityOf(-3) != 0 || PopularityOf(1e30) < last {
		t.Error("none, or a very high one, is out of order")
	}
}
