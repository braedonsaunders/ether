package livetv

import (
	"encoding/json"
	"os"
	"slices"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// The Home live row starts with the channels this viewer tuned most
// recently, then follows the lineup. The tune times survive a restart in
// Options.RecentsFile.

// recentFirst puts the viewer's recently tuned channels ahead of the Home
// selection, most recent first, and keeps the row at limit entries.
func (s *Service) recentFirst(u *core.User, ids []string, limit int) []string {
	watched, _ := s.viewerRecentWatched(u)
	if len(watched) == 0 {
		return ids[:min(max(limit, 0), len(ids))]
	}
	recent := make([]string, 0, len(watched))
	for id := range watched {
		recent = append(recent, id)
	}
	slices.SortFunc(recent, func(a, b string) int { return watched[b].Compare(watched[a]) })
	out := make([]string, 0, max(limit, 0))
	seen := make(map[string]bool, len(recent))
	for _, id := range append(recent, ids...) {
		if len(out) >= limit {
			break
		}
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// homeRecentRevision changes when the viewer tunes a channel, so a persisted
// Home row is rebuilt in the new order.
func (s *Service) homeRecentRevision(u *core.User) string {
	_, gen := s.viewerRecentWatched(u)
	if gen == 0 {
		return ""
	}
	return ":r" + strconv.FormatUint(gen, 10)
}

// loadRecentsLocked reads the saved tune times once; s.mu held.
func (s *Service) loadRecentsLocked() {
	if s.recentsLoaded {
		return
	}
	s.recentsLoaded = true
	if s.o.RecentsFile == "" {
		return
	}
	data, err := os.ReadFile(s.o.RecentsFile)
	if err != nil {
		return
	}
	var saved map[int64]map[string]time.Time
	if json.Unmarshal(data, &saved) != nil {
		return
	}
	if s.viewerWatched == nil {
		s.viewerWatched = make(map[int64]map[string]time.Time)
	}
	if s.viewerWatchedGen == nil {
		s.viewerWatchedGen = make(map[int64]uint64)
	}
	for viewer, m := range saved {
		cur := s.viewerWatched[viewer]
		if cur == nil {
			cur = make(map[string]time.Time, len(m))
			s.viewerWatched[viewer] = cur
		}
		for id, at := range m {
			if at.After(cur[id]) {
				cur[id] = at
			}
		}
		s.viewerWatchedGen[viewer]++
	}
}

// saveRecentsLocked writes the tune times atomically; s.mu held.
func (s *Service) saveRecentsLocked() {
	if s.o.RecentsFile == "" {
		return
	}
	data, err := json.Marshal(s.viewerWatched)
	if err != nil {
		return
	}
	tmp := s.o.RecentsFile + ".tmp"
	if os.WriteFile(tmp, data, 0o600) == nil {
		_ = os.Rename(tmp, s.o.RecentsFile)
	}
}
