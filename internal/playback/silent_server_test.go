package playback

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// silentSource sends nothing for reads that begin before until. When it rests, it waits
// by its own choice and doesn't ask its server.
type silentSource struct {
	core.MediaSource
	since, until time.Time
	rests        bool
}

func (*silentSource) RetryDirectPlay() bool { return true }

func (s *silentSource) SilentFor() time.Duration {
	if now := time.Now(); !s.rests && now.Before(s.until) {
		return now.Sub(s.since)
	}
	return 0
}

func (s *silentSource) ReadAtConcurrentContext(ctx context.Context, p []byte, off int64) (int, error) {
	if err := sleepWithin(ctx, nil, time.Until(s.until)); err != nil {
		return 0, err
	}
	return s.ReadAt(p, off)
}

func (s *silentSource) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	return s.ReadAtConcurrentContext(ctx, p, off)
}

// A film that plays as it is, whose server goes silent in the middle: the connection
// stays, nothing comes.
func TestDirectPlayLeavesAServerThatGoesSilent(t *testing.T) {
	const never = time.Hour
	for _, tc := range []struct {
		name        string
		copies      []string
		silent      time.Duration
		rests, stay bool          // the source rests; the app can't change over
		leaves      time.Duration // when the player gives up
		from, to    time.Duration // when the response ends
		whole       bool          // with all its bytes
		plays, next string        // after it, and at the next press
	}{
		{"for good", []string{"A", "B"}, never, false, false, never, 17 * time.Second, 25 * time.Second, false, "B", "B"},
		{"for a moment", []string{"A", "B"}, 10 * time.Second, false, false, never, 10 * time.Second, 11 * time.Second, true, "A", "A"},
		{"until a new link brings it back", []string{"A", "B"}, 16 * time.Second, false, false, never, 16 * time.Second, 17 * time.Second, true, "A", "A"},
		{"without another copy", []string{"A"}, 40 * time.Second, false, false, never, 40 * time.Second, 41 * time.Second, true, "A", "A"},
		{"a rest isn't silence", []string{"A", "B"}, 40 * time.Second, true, false, never, 40 * time.Second, 41 * time.Second, true, "A", "A"},
		{"and the player gives up", []string{"A", "B"}, never, false, true, 30 * time.Second, 30 * time.Second, 31 * time.Second, false, "A", "B"},
		{"and the player gives up, without another copy", []string{"A"}, never, false, true, 30 * time.Second, 30 * time.Second, 31 * time.Second, false, "A", "A"},
		{"and the viewer stops soon", []string{"A", "B"}, never, false, true, 5 * time.Second, 5 * time.Second, 6 * time.Second, false, "A", "A"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var copies []*fakeRelease
				for _, id := range tc.copies {
					copies = append(copies, mkv(id, 200_000, 100*time.Second))
				}
				h := newBubbleHarness(t, copies, tc.copies, ownSource, func(_ *harness, o *Options) {
					o.Now, o.SpeedCheckInterval = time.Now, 2*time.Second
				})
				for i := range h.resolver.candidates {
					h.resolver.candidates[i].Protocol = core.ProtocolTorrent
				}
				ps := h.prepare(owner, movieKey, "tv")
				s := h.m.lookup(ps.ID)
				h.m.SetDecision(s.id, core.Decision{Kind: core.DecisionDirectPlay})
				g := s.current()
				<-g.indexReady
				if err := h.m.streamClient(t.Context(), new(bytes.Buffer), s, 0, 100_000); err != nil {
					t.Fatal(err)
				}
				s.mu.Lock()
				if tc.stay {
					s.caps.Protocol = "jellyfin"
				}
				s.viewerState = "playing"
				s.mu.Unlock()

				began := time.Now()
				src := &silentSource{MediaSource: g.src, since: began, until: began.Add(tc.silent), rests: tc.rests}
				g.src = src
				ctx, leave := context.WithTimeout(t.Context(), tc.leaves)
				defer leave()
				var film bytes.Buffer
				err := h.m.streamClient(ctx, &film, s, 100_000, 100_000)
				if took := time.Since(began); took < tc.from || took > tc.to {
					t.Errorf("the response ended after %v: %v", took, err)
				}
				if whole := bytes.Equal(film.Bytes(), expected("A", 100_000, 100_000)); whole != tc.whole || !whole && film.Len() != 0 {
					t.Errorf("%d bytes: %v", film.Len(), err)
				}
				if tc.leaves == never && !tc.whole && !errors.Is(err, errEndResponse) {
					t.Errorf("the response ended with %v", err)
				}
				if id := s.current().releaseID(); id != tc.plays {
					t.Errorf("plays %s, want %s", id, tc.plays)
				}
				if _, alive := h.m.Session(ps.ID); !alive {
					t.Fatal("the play has ended")
				}
				synctest.Wait()

				h.m.Stop(ps.ID)
				h.engine.wrap = func(id string, opened core.MediaSource) core.MediaSource {
					if id != "A" {
						return opened
					}
					return &silentSource{MediaSource: opened, since: time.Now(), until: src.until}
				}
				if next := h.prepare(owner, movieKey, "tv"); next.Resolution.Release.ID != tc.next {
					t.Errorf("the next press plays %s, want %s", next.Resolution.Release.ID, tc.next)
				}
			})
		})
	}
}
