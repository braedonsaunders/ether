package personalize

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestSharedShowcaseCacheHonorsEpochAndTTL(t *testing.T) {
	e := &Engine{}
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	input := map[string][]core.Title{
		"Drama": {{Key: core.MovieKey(1), Title: "Drama One"}},
	}
	e.sharedShowcasePut(7, now, input)

	got, ok := e.sharedShowcaseGet(7, now.Add(time.Minute))
	if !ok || len(got["Drama"]) != 1 || got["Drama"][0].Key != core.MovieKey(1) {
		t.Fatalf("cache hit = %v %+v", ok, got)
	}
	if _, ok := e.sharedShowcaseGet(8, now.Add(time.Minute)); ok {
		t.Fatal("stale policy epoch should miss")
	}
	if _, ok := e.sharedShowcaseGet(7, now.Add(sharedBrowseTTL+time.Second)); ok {
		t.Fatal("expired showcase cache should miss")
	}
}
