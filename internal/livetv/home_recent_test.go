package livetv

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestHomeRowStartsWithRecentChannelsAndSurvivesRestart(t *testing.T) {
	file := filepath.Join(t.TempDir(), "recents.json")
	clock := time.Date(2026, 12, 21, 16, 0, 0, 0, time.UTC)
	s := &Service{o: Options{RecentsFile: file, Now: func() time.Time { return clock }}}
	u := &core.User{ID: 1}
	s.NoteViewerWatched(1, "c5")
	clock = clock.Add(time.Minute)
	s.NoteViewerWatched(1, "c9")
	got := s.recentFirst(u, []string{"c1", "c2", "c5", "c3"}, 4)
	if want := []string{"c9", "c5", "c1", "c2"}; !slices.Equal(got, want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
	again := &Service{o: Options{RecentsFile: file, Now: func() time.Time { return clock }}}
	if got := again.recentFirst(u, []string{"c1"}, 3); !slices.Equal(got, []string{"c9", "c5", "c1"}) {
		t.Fatalf("after restart = %v", got)
	}
	if got := again.recentFirst(&core.User{ID: 2}, []string{"c1", "c2"}, 1); !slices.Equal(got, []string{"c1"}) {
		t.Fatalf("other viewer = %v", got)
	}
}
