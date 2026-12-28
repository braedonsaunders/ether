package playback

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// pausedSource is a source that failed for now and is asked again at until.
type pausedSource struct{ until time.Time }

func (p pausedSource) Error() string          { return "the server says: try again later" }
func (p pausedSource) Unwrap() error          { return core.ErrSourceUnavailable }
func (p pausedSource) PausedUntil() time.Time { return p.until }

// troubledResolver answers the first presses with failures, then as usual.
type troubledResolver struct {
	*fakeResolver
	took     time.Duration
	failures func(call int) error
	asked    int
}

func (r *troubledResolver) Resolve(ctx context.Context, req core.ResolveRequest) (*core.Resolution, error) {
	r.asked++
	if err := r.failures(r.asked); err != nil {
		time.Sleep(r.took)
		return nil, err
	}
	return r.fakeResolver.Resolve(ctx, req)
}

// A source that fails for a moment doesn't refuse the first press. Ether looks once
// more by itself, once only, and nobody waits for a copy that is dead or a server
// that stays away.
func TestFirstPressOutlastsAMomentOfTrouble(t *testing.T) {
	const took = 2500 * time.Millisecond
	moment := func() error { return fmt.Errorf("read the layout: %w", pausedSource{time.Now().Add(2 * time.Second)}) }
	dead := fmt.Errorf("%w: every copy failed: %w", core.ErrNotAvailable, core.ErrArticleMissing)
	for _, tc := range []struct {
		name     string
		took     time.Duration
		failures func(int) error
		quiet    bool // nobody pressed Play
		plays    bool
		asked    int
		after    time.Duration
	}{
		{name: "for a moment", failures: func(n int) error {
			if n == 1 {
				return moment()
			}
			return nil
		}, plays: true, asked: 2, after: took + pressAgainAfter},
		{name: "for good", failures: func(int) error { return moment() }, asked: 2, after: 2*took + pressAgainAfter},
		{name: "one copy dead, the other in trouble", failures: func(n int) error {
			if n == 1 {
				return errors.Join(core.ErrArticleMissing, moment())
			}
			return nil
		}, plays: true, asked: 2, after: took + pressAgainAfter},
		{name: "a dead copy", failures: func(int) error { return dead }, asked: 1, after: took},
		{name: "a server that is paused for long", failures: func(int) error { return pausedSource{time.Now().Add(time.Minute)} }, asked: 1, after: took},
		{name: "a viewer who has waited long already", took: 7 * time.Second, failures: func(int) error { return moment() }, asked: 1, after: 7 * time.Second},
		{name: "no viewer", quiet: true, failures: func(int) error { return moment() }, asked: 1, after: took},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := &troubledResolver{took: took, failures: tc.failures}
				if tc.took > 0 {
					r.took = tc.took
				}
				h := newBubbleHarness(t, []*fakeRelease{mkv("only", 200_000, time.Minute)}, []string{"only"})
				r.fakeResolver = h.resolver
				h.m.deps.Resolver = r
				ctx := core.WithExplicitPlay(t.Context())
				if tc.quiet {
					ctx = t.Context()
				}
				pressed := time.Now()
				ps, err := h.m.Prepare(ctx, owner, movieKey, defaultCaps("tv"))
				if (err == nil) != tc.plays || tc.plays && ps == nil {
					t.Fatalf("press = %+v, %v", ps, err)
				}
				if waited := time.Since(pressed); r.asked != tc.asked || waited < tc.after || waited > tc.after+time.Second/2 {
					t.Fatalf("asked %d times in %v, want %d in %v", r.asked, waited, tc.asked, tc.after)
				}
			})
		})
	}
}

// A copy that passed its check and can't be opened now is the same trouble.
func TestCopiesThatCannotBeOpenedNowKeepThePause(t *testing.T) {
	pause := pausedSource{time.Now().Add(time.Second)}
	if err := releasesFailed(2, fmt.Errorf("open: %w", pause), false); !errors.Is(err, core.ErrNotAvailable) || core.SourcePausedUntil(err) != pause.until {
		t.Fatalf("paused until %v: %v", core.SourcePausedUntil(err), err)
	}
	if err := releasesFailed(2, core.ErrArticleMissing, false); !core.SourcePausedUntil(err).IsZero() {
		t.Fatalf("dead copies are asked for again: %v", err)
	}
}

// Who leaves meanwhile is not waited for.
func TestFirstPressEndsWithItsViewer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := &Manager{log: slog.New(slog.DiscardHandler)}
		ctx, leave := context.WithCancel(core.WithExplicitPlay(t.Context()))
		time.AfterFunc(time.Second, leave)
		began := time.Now()
		if m.pressAgain(ctx, &session{}, began, pausedSource{began.Add(time.Second)}) || time.Since(began) != time.Second {
			t.Fatalf("waited %v for a viewer who has left", time.Since(began))
		}
	})
}
