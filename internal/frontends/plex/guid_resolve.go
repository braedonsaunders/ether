package plex

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// maxGUIDResolves bounds the plex.tv identities queued for background
// resolution at once.
const maxGUIDResolves = 64

type guidResolution struct {
	done chan struct{}
	key  frontend.RatingKey
	err  error
}

func (s *Server) resolveGUID(ctx context.Context, guid string) (frontend.RatingKey, error) {
	resolution := s.resolveGUIDsLater([]string{guid})
	if resolution == nil {
		return 0, frontend.ErrNotAvailable
	}
	select {
	case <-resolution.done:
		return resolution.key, resolution.err
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// resolveGUIDsLater verifies and stores missing mappings away from metadata
// requests. A single-key lookup can wait for its shared result within its
// deadline. Batch reads can use the mappings the next time they ask.
func (s *Server) resolveGUIDsLater(guids []string) *guidResolution {
	guidSrc := s.libraryGUIDs()
	if guidSrc == nil || len(guids) == 0 {
		return nil
	}
	type job struct {
		guid   string
		result *guidResolution
	}
	s.guidResolveMu.Lock()
	if s.guidResolving == nil {
		s.guidResolving = map[string]*guidResolution{}
	}
	var queued []job
	for _, guid := range guids {
		if len(s.guidResolving) >= maxGUIDResolves {
			break
		}
		if s.guidResolving[guid] == nil {
			result := &guidResolution{done: make(chan struct{})}
			s.guidResolving[guid] = result
			queued = append(queued, job{guid, result})
		}
	}
	first := s.guidResolving[guids[0]]
	s.guidResolveMu.Unlock()
	if len(queued) > 0 {
		go func() {
			for _, j := range queued {
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				j.result.key, j.result.err = guidSrc.Lookup(ctx, j.guid)
				cancel()
				if j.result.err != nil {
					s.log.Debug("plex identity unresolved", "guid", j.guid, "err", j.result.err)
				}
				s.guidResolveMu.Lock()
				delete(s.guidResolving, j.guid)
				close(j.result.done)
				s.guidResolveMu.Unlock()
			}
		}()
	}
	return first
}
