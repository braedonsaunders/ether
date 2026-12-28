package personalize

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	// showcaseKept is how long the acclaimed titles of the genres are good for. They are
	// the most popular ones of a genre, which change from day to day.
	showcaseKept = 10 * time.Minute
	// showcaseMost is for how many different limits they are kept at once.
	showcaseMost = 4
)

// showcaseWindows are the popular titles of each genre, read once for all viewers with the
// same limits. The question walks through the most popular titles of the whole library, on
// a slow disk for ten seconds and longer, and each save of a viewer's suggestions asked it.
type showcaseWindows struct {
	mu     sync.Mutex
	kept   map[string]*showcaseWindow
	asking map[string]chan struct{} // closes when the question for these limits is answered
}

type showcaseWindow struct {
	genres map[string][]core.Title
	at     time.Time
}

func (s *showcaseWindows) read(ctx context.Context, key string, now time.Time, ask func() (map[string][]core.Title, bool, error)) (map[string][]core.Title, bool, error) {
	done := make(chan struct{})
	for {
		s.mu.Lock()
		if window := s.kept[key]; window != nil && now.Sub(window.at).Abs() < showcaseKept {
			s.mu.Unlock()
			return window.genres, true, nil
		}
		asking := s.asking[key]
		if asking == nil {
			if s.asking == nil {
				s.asking = map[string]chan struct{}{}
			}
			s.asking[key] = done
			s.mu.Unlock()
			break
		}
		s.mu.Unlock()
		select {
		case <-asking: // it may have failed
		case <-ctx.Done():
			return nil, true, ctx.Err()
		}
	}
	defer func() {
		s.mu.Lock()
		delete(s.asking, key)
		s.mu.Unlock()
		close(done)
	}()
	if err := ctx.Err(); err != nil {
		return nil, true, err
	}
	genres, supported, err := ask()
	if err != nil || !supported || ctx.Err() != nil {
		return genres, supported, err
	}
	window := &showcaseWindow{genres, now}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.kept == nil {
		s.kept = map[string]*showcaseWindow{}
	}
	s.kept[key] = window
	for len(s.kept) > showcaseMost {
		oldest := key
		for k, w := range s.kept {
			if w.at.Before(s.kept[oldest].at) {
				oldest = k
			}
		}
		if oldest == key {
			break
		}
		delete(s.kept, oldest)
	}
	time.AfterFunc(showcaseKept, func() { // the memory goes back
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.kept[key] == window {
			delete(s.kept, key)
		}
	})
	return genres, true, nil
}

// showcaseKey names what the titles of the genres depend on besides the library.
func (b *builder) showcaseKey() string {
	var rules int64
	if b.e.opts.CatalogRulesRevision != nil {
		rules = b.e.opts.CatalogRulesRevision(&b.user)
	}
	if rules != 0 { // of their own
		return fmt.Sprintf("%s|%d|%d", viewerLimits(b.user), b.user.ID, rules)
	}
	return viewerLimits(b.user)
}
