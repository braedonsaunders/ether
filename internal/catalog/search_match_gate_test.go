package catalog

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// The search of the pages (StoredRootSearchPage) answers the questions of the
// quality gate at least as well as the titles in memory, which answer while an
// update runs and as 0.4.1 did: typing errors, sequels, remakes, other languages.
func TestPagedSearchAnswersTheGate(t *testing.T) {
	if testing.Short() || raceEnabled {
		t.Skip("builds a 38k-title library")
	}
	raw, err := os.ReadFile(filepath.Join(searchGateDir, "baseline.json"))
	if err != nil {
		t.Fatal(err)
	}
	var base gateBaseline
	if err := json.Unmarshal(raw, &base); err != nil {
		t.Fatal(err)
	}
	g := newSearchGate(t)
	// While others keep the database busy, the file is not made at once and the search
	// says that something else has to answer.
	for end := time.Now().Add(5 * time.Minute); ; time.Sleep(100 * time.Millisecond) {
		if ready, err := g.c.StoredSearchReady(t.Context()); err != nil {
			t.Fatal(err)
		} else if ready {
			break
		} else if time.Now().After(end) {
			t.Fatal("the file of names was never made")
		}
	}
	var results []gateResult
	for _, q := range loadGateCorpus(t) {
		types := q.types()
		if types == nil {
			types = []core.MediaType{core.TypeMovie, core.TypeShow}
		}
		var filters []core.Filter
		for _, typ := range types {
			filters = append(filters, core.Filter{Type: typ})
		}
		page, handled, err := g.c.StoredRootSearchPage(t.Context(), q.Query, types, filters, core.SearchPageOrder{}, 0, gateLimit, nil, nil, nil, nil)
		if err != nil || !handled {
			t.Fatalf("%q: answered %t, %v", q.Query, handled, err)
		}
		if page.Total < len(page.Items) {
			t.Errorf("%q: %d titles shown, %d counted", q.Query, len(page.Items), page.Total)
		}
		want := map[core.RatingKey]bool{}
		for _, s := range append([]string{q.Top1}, q.Alt...) {
			key, err := gateKey(s)
			if err != nil {
				t.Fatal(err)
			}
			want[key] = true
		}
		r := gateResult{ID: q.id(), Class: q.Class}
		for i, item := range page.Items {
			if want[item.Key] {
				r.Rank = i + 1
				break
			}
		}
		if was := base.Ranks[r.ID]; r.Rank != 1 && was == 1 {
			t.Logf("%s %q: %s is number %d of %d, it was first", q.Class, r.ID, q.Top1, r.Rank, page.Total)
		}
		results = append(results, r)
		g.reset(t)
	}
	for class, got := range summarize(results) {
		if want := base.Classes[class]; got.Top1 < want.Top1 {
			t.Errorf("%s: %.4f of the questions have the right title first, it was %.4f", class, got.Top1, want.Top1)
		}
	}
}
