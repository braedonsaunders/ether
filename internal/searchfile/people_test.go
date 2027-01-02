package searchfile

import (
	"cmp"
	"context"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Whatever happens to people, a search finds those with the words, the most credited
// first, as one would who looks through all of them.
func TestPeopleAreFoundInTheOrderOfTheirCredits(t *testing.T) {
	rng := rand.New(rand.NewPCG(5, 8))
	everybody := map[int64]Person{}
	names := []string{"ann", "anna", "lee", "leek", "milo", "gornu"}
	someone := func(id int64) Person {
		return Person{ID: id, Name: names[rng.IntN(len(names))] + " " + names[rng.IntN(len(names))], Credits: 1 + rng.IntN(5)*rng.IntN(40_000)}
	}
	for range 200 {
		p := someone(1 + rng.Int64N(5000))
		everybody[p.ID] = p
	}
	sorted := func() []Person {
		var all []Person
		for _, p := range everybody {
			p.Credits = min(p.Credits, creditsMost)
			all = append(all, p)
		}
		slices.SortFunc(all, func(a, b Person) int { return cmp.Or(cmp.Compare(b.Credits, a.Credits), cmp.Compare(a.ID, b.ID)) })
		return all
	}
	ix, err := Open(t.Context(), filepath.Join(t.TempDir(), "search.db"), testLanguage)
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	if err := ix.Fill(t.Context(), State{Word: 1, Next: 2, Applied: 7}, nil, func(context.Context, int64) ([]Title, error) { return nil, nil },
		func(_ context.Context, take func(Person) error) error {
			for _, p := range sorted() {
				if err := take(p); err != nil {
					return err
				}
			}
			return nil
		}, nil); err != nil {
		t.Fatal(err)
	}
	check := func(why string) {
		t.Helper()
		all := sorted()
		for _, word := range []string{"a", "an", "ann", "anna", "lee", "leek", "g", "nobody"} {
			for _, beginning := range []bool{true, false} {
				var want []Person
				for _, p := range all {
					if len(want) < 10 && slices.ContainsFunc(strings.Fields(p.Name), func(w string) bool { return w == word || beginning && strings.HasPrefix(w, word) }) {
						want = append(want, p)
					}
				}
				got, err := ix.MatchPeople(t.Context(), Token(word, beginning), 10)
				if err != nil || !slices.Equal(got, want) {
					t.Fatalf("%s, %q: %v, %v, want %v", why, word, got, err, want)
				}
			}
		}
		byID, err := ix.PeopleAfter(t.Context(), 1000, 3000)
		if err != nil {
			t.Fatal(err)
		}
		all = slices.DeleteFunc(all, func(p Person) bool { return p.ID <= 1000 || p.ID > 3000 })
		slices.SortFunc(all, func(a, b Person) int { return cmp.Compare(a.ID, b.ID) })
		if !slices.Equal(byID, all) {
			t.Fatalf("%s: by id %d people, want %d", why, len(byID), len(all))
		}
		for id := range int64(5001) {
			strangers, err := ix.Strangers(t.Context(), []int64{id, id})
			if _, known := everybody[id]; err != nil || known != (len(strangers) == 0) {
				t.Fatalf("%s: %d is a stranger: %v, %v", why, id, strangers, err)
			}
		}
	}
	check("filled")
	for range 5 {
		var batch []Person
		for range 40 {
			p := someone(1 + rng.Int64N(5000))
			if rng.IntN(3) == 0 {
				for id := range everybody {
					p = Person{ID: id} // gone
					break
				}
			}
			if p.Credits == 0 {
				delete(everybody, p.ID)
			} else {
				everybody[p.ID] = p
			}
			batch = append(batch, p)
		}
		if err := ix.Apply(t.Context(), Batch{People: batch, Applied: 8}); err != nil {
			t.Fatal(err)
		}
		check("after a batch")
	}
}
