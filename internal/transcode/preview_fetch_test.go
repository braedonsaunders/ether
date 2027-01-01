package transcode

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestAheadFetch(t *testing.T) {
	for _, tc := range []struct {
		name    string
		replies []error
		want    []time.Duration
	}{
		{"order", nil, seconds(600, 0, 360, 300, 420, 240, 480, 180, 540, 120, 60)},
		{"incomplete", make([]error, 5), seconds(0, 60, 0, 0, 0, 0)},
		{"longer keyframe", make([]error, 1), seconds(0, 0, 60)},
		{"waiting for a play", []error{core.ErrNotAvailable}, seconds(0, 0, 60)},
		{"interrupted dial", []error{context.Canceled}, seconds(0, 0, 60)},
		{"allowance and play recover", []error{core.ErrBudgetExhausted, core.ErrNotAvailable, core.ErrPreviewBusy}, seconds(0, 0, 0, 0, 60)},
		{"failed sends", []error{core.ErrSourceUnavailable}, seconds(0, 60, 0)},
		{"redirects", make([]error, 5), seconds(0, 60, 0, 0, 0, 0)},
		{"silent range", make([]error, 5), seconds(0, 60, 0, 0, 0, 0)},
		{"service refused", []error{core.ErrPreviewRefused, core.ErrDebridThrottled, core.ErrPreviewRefused, core.ErrDebridThrottled, core.ErrPreviewRefused}, seconds(0, 60, 0, 0, 0, 0)},
		{"past deadline", []error{core.ErrNotAvailable}, seconds(0, 0, 60)},
		{"full", []error{core.ErrPreviewFull}, seconds(0)},
		{"too large", []error{errors.ErrUnsupported}, seconds(0, 60)},
		{"restored", nil, seconds(60)},
		{"held only", nil, nil},
		{"no header", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inAheadBubble(t, nil, func(t *testing.T, r *aheadRig) {
				src := r.source("film", 2*time.Minute)
				var pos time.Duration
				if tc.name == "order" {
					src.Info.Duration = 11 * time.Minute
					pos = 330 * time.Second
				}
				if tc.name == "restored" {
					r.arrive(0)
					r.report(src, 0)
					r.through()
					r.thumbs.LeaveTrickplayAhead("film")
					synctest.Wait()
					r.pushOut()
					clear(r.here)
					r.take()
				}
				var calls []time.Duration
				if tc.name == "held only" {
					r.arrive(10)
				} else {
					start := time.Now()
					zero := 0
					fetch := func(_ context.Context, _ string, at time.Duration) (int, error) {
						calls = append(calls, at)
						r.set(func() { delete(r.lost, at) })
						if at == 0 && zero < len(tc.replies) {
							err := tc.replies[zero]
							zero++
							switch tc.name {
							case "longer keyframe": // only the decoder can tell
								r.set(func() { r.lost[at] = true })
								r.arrive(0)
								return 1, nil
							case "redirects":
								return 4, core.ErrSourceUnavailable
							case "silent range":
								time.Sleep(time.Second)
								return 1, context.Canceled
							case "failed sends", "incomplete", "service refused":
								return 1, err
							case "waiting for a play":
								return 0, core.PreviewLoading(time.Now())
							case "past deadline":
								return 0, &core.SourceCooldownError{Until: start.Add(-time.Second), Cause: err}
							}
							return 0, err
						}
						if at == 0 {
							var wait time.Duration
							switch tc.name {
							case "past deadline":
								wait = aheadWatch
							case "waiting for a play", "interrupted dial":
								wait = time.Second
							case "allowance and play recover":
								wait = time.Duration(len(tc.replies)) * aheadIdle
							}
							if wait > 0 && time.Since(start) != wait {
								t.Errorf("waited %v, want %v", time.Since(start), wait)
							}
						}
						r.arrive(int(at / time.Second))
						return 1, nil
					}
					r.thumbs.ahead.Fetch = fetch
				}
				if tc.name == "no header" {
					r.thumbs.ahead.Held = func(string) (func(time.Duration) bool, bool) { return nil, false }
				}
				r.report(src, pos)
				time.Sleep(3 * time.Minute)
				synctest.Wait()
				if !slices.Equal(calls, tc.want) {
					t.Errorf("fetched %v, want %v", calls, tc.want)
				}
				switch tc.name {
				case "held only":
					r.made("without fetching", 10)
				case "silent range":
					r.made("while interrupted", 60)
					r.arrive(0)
					r.through()
					r.made("held after the last fetch", 0)
				case "full":
					r.arrive(60)
					r.through()
					r.made("after full", 60)
				case "no header":
					r.made("without a header")
				case "longer keyframe":
					r.made("again with the rest", 0, 0, 60)
				default:
					want := slices.Clone(tc.want)
					for range tc.replies {
						i := slices.Index(want, 0)
						want = slices.Delete(want, i, i+1)
					}
					if got := r.take(); !slices.Equal(got, want) {
						t.Errorf("made %v, want %v", got, want)
					}
				}
			})
		})
	}
}

// The held work of even the last title goes before any fetch. Interrupting
// the first fetch still gives the next viewer a turn.
func TestAheadFetchGivesWay(t *testing.T) {
	for _, end := range []string{"requested", "leave", "disabled", "spacing", "off", "cut off"} {
		t.Run(end, func(t *testing.T) {
			inAheadBubble(t, nil, func(t *testing.T, r *aheadRig) {
				a, b := r.source("a", time.Minute), r.source("b", 2*time.Minute)
				r.refused = true
				r.arrive(0)
				held := r.thumbs.ahead.Held
				r.thumbs.ahead.Held = func(input string) (func(time.Duration) bool, bool) {
					if input == a.InputURL {
						return func(time.Duration) bool { return false }, false
					}
					return held(input)
				}
				var calls []string
				var ended bool
				fetch := func(ctx context.Context, input string, _ time.Duration) (int, error) {
					calls = append(calls, input)
					if len(calls) == 1 {
						if len(r.frames("b")[0]) == 0 {
							t.Error("fetched before a held frame")
						}
						if end != "cut off" {
							<-ctx.Done()
						}
						ended = true
						return 0, context.Canceled
					}
					return 0, core.ErrPreviewFull
				}
				r.thumbs.ahead.Fetch = fetch
				r.report(a, 0)
				r.report(b, 0)
				r.set(func() { r.refused = false })
				time.Sleep(20 * time.Second)
				synctest.Wait()
				if len(calls) == 0 || calls[0] != a.InputURL {
					t.Fatalf("first fetch %v", calls)
				}
				switch end {
				case "requested":
					r.request(r.source("other", time.Minute), 0)
				case "leave":
					r.thumbs.LeaveTrickplayAhead("a")
				case "disabled":
					r.thumbs.SetPreviewEnabled(false)
				case "spacing":
					r.thumbs.SetPreviewAhead(20 * time.Second)
				case "off":
					r.thumbs.SetPreviewAhead(0)
				}
				synctest.Wait()
				if !ended {
					t.Fatal("fetch still running")
				}
				if end == "cut off" && (len(calls) < 2 || calls[1] != b.InputURL) {
					t.Fatalf("turns %v", calls)
				}
			})
		})
	}
}

func TestAheadFetchPriority(t *testing.T) {
	for _, tc := range []struct {
		name        string
		first, last string
	}{
		{"alone", "a", "a"}, {"paused first", "b", "a"}, {"paused last", "a", "b"}, {"buffering first", "c", "a"}, {"buffering last", "a", "c"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inAheadBubble(t, nil, func(t *testing.T, r *aheadRig) {
				a := r.source("a", 6*time.Minute)
				playing := func(input string) bool { return input == a.InputURL }
				r.thumbs.ahead.Playing = playing
				r.slow = 2500 * time.Millisecond
				r.refused = true
				for i := 0; i < 360; i += 10 {
					if i%60 != 0 || i == 0 {
						r.arrive(i)
					}
				}
				var sent []time.Duration
				var next time.Time
				r.thumbs.ahead.Fetch = func(ctx context.Context, input string, at time.Duration) (int, error) {
					if !playing(input) {
						return 0, core.ErrNotAvailable
					}
					if time.Now().Before(next) {
						return 0, &core.SourceCooldownError{Until: next, Cause: core.ErrNotAvailable}
					}
					next = time.Now().Add(5 * time.Second)
					sent = append(sent, at)
					r.arrive(int(at / time.Second))
					return 1, nil
				}
				for _, viewer := range []string{tc.first, tc.last} {
					src := r.source(viewer, a.Info.Duration)
					src.ReleaseID = a.ReleaseID
					r.report(src, 0)
				}
				r.set(func() { r.refused = false })
				time.Sleep(90 * time.Second)
				synctest.Wait()
				if !slices.Equal(sent, seconds(60, 120, 180, 240, 300)) {
					t.Fatalf("fetched %v", sent)
				}
				if got := r.take(); len(got) < 6 || !slices.Equal(got[:6], seconds(0, 60, 120, 180, 240, 300)) {
					t.Errorf("made %v", got)
				}
			})
		})
	}
}

func TestAheadFetchPace(t *testing.T) {
	for _, secondsApart := range []int{1, 2, 5, 9} {
		t.Run(fmt.Sprintf("every %ds", secondsApart), func(t *testing.T) {
			every := time.Duration(secondsApart) * time.Second
			inAheadBubble(t, nil, func(t *testing.T, r *aheadRig) {
				r.slow = 100 * time.Millisecond
				src := r.source("a", 3*time.Minute)
				var sends []time.Time
				var next time.Time

				r.thumbs.ahead.Fetch = func(ctx context.Context, input string, at time.Duration) (int, error) {
					if time.Now().Before(next) {
						return 0, &core.SourceCooldownError{Until: next, Cause: core.ErrNotAvailable}
					}
					sends = append(sends, time.Now())
					next = time.Now().Add(5 * time.Second)
					r.arrive(int(at / time.Second))
					return 1, nil
				}
				start := time.Now()
				r.report(src, 0)
				r.arrive(10, 20)
				// Interrupt during the gaps. At exactly ten seconds a play
				// could legitimately cancel the third fetch as it starts.
				time.Sleep(250 * time.Millisecond)
				for range 18 * time.Second / every {
					time.Sleep(every)
					r.thumbs.mu.Lock()
					r.thumbs.ahead.yieldLocked()
					r.thumbs.mu.Unlock()
					synctest.Wait()
				}
				if len(sends) != 3 || sends[0] != start || sends[1].Sub(sends[0]) != 5*time.Second || sends[2].Sub(sends[1]) != 5*time.Second {
					t.Fatalf("sent at %v", sends)
				}
				if got := r.take(); !slices.Equal(got, seconds(0, 10, 20, 60, 120)) {
					t.Fatalf("during gap: %v", got)
				}
			})
		})
	}
}
