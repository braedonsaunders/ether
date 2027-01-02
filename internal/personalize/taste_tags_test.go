package personalize

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestTasteTagsAreWorkedOutOncePerModel(t *testing.T) {
	h := newHarness(t, nil)
	u := &core.User{ID: 987}
	model := func(genre string) {
		ts := buildTaste(tasteInput{userID: u.ID, now: testNow, loc: time.UTC})
		ts.Genre = map[string]float64{genre: 0.8, "Horror": -0.5}
		h.e.mu.Lock()
		h.e.models[u.ID] = &userModel{user: *u, builtAt: testNow, taste: ts}
		h.e.mu.Unlock()
	}
	model("Drama")
	first := h.e.TasteTags(context.Background(), u)
	if !slices.Equal(first, []string{"drama"}) {
		t.Fatalf("tags = %v", first)
	}
	if again := h.e.TasteTags(context.Background(), u); &again[0] != &first[0] {
		t.Fatal("the same model was worked out again")
	}
	model("Comedy")
	if next := h.e.TasteTags(context.Background(), u); !slices.Equal(next, []string{"comedy"}) {
		t.Fatalf("a new model kept the old tags: %v", next)
	}
}

func TestTasteTagsGoWithTheModel(t *testing.T) {
	h := newHarness(t, nil)
	for _, id := range []int64{987, 988} {
		ts := buildTaste(tasteInput{userID: id, now: testNow, loc: time.UTC})
		ts.Genre = map[string]float64{"Drama": 0.8}
		h.e.mu.Lock()
		h.e.models[id] = &userModel{user: core.User{ID: id}, builtAt: testNow, publishedInputAt: testNow, taste: ts}
		h.e.modelUsed[id] = testNow
		h.e.mu.Unlock()
		h.e.tasteTagsMu.Lock()
		if h.e.tasteTags == nil {
			h.e.tasteTags = map[int64]tasteTags{}
		}
		h.e.tasteTags[id] = tasteTags{from: ts, tags: []string{"drama"}}
		h.e.tasteTagsMu.Unlock()
	}
	kept := func() (ids []int64) {
		h.e.tasteTagsMu.Lock()
		defer h.e.tasteTagsMu.Unlock()
		for id := range h.e.tasteTags {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		return ids
	}
	h.e.pruneMemos(testNow)
	if got := kept(); !slices.Equal(got, []int64{987, 988}) {
		t.Fatalf("names kept while the models are in use: %v", got)
	}
	// One model goes at once, the other one because its viewer is away.
	h.e.mu.Lock()
	delete(h.e.models, 987)
	h.e.mu.Unlock()
	h.e.pruneMemos(testNow)
	if got := kept(); !slices.Equal(got, []int64{988}) {
		t.Fatalf("names kept after one model went: %v", got)
	}
	h.e.pruneMemos(testNow.Add(modelIdle))
	if got := kept(); len(got) != 0 {
		t.Fatalf("names kept after both models went: %v", got)
	}
}
