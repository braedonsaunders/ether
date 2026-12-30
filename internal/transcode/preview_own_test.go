package transcode

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// ownRunner also answers a seek in a local file, with a picture of its own.
type ownRunner struct {
	*aheadRig
	seeks atomic.Int32
	exact []byte
}

func (r *ownRunner) Run(ctx context.Context, cmd Command) error {
	if cmd.Stdout == nil {
		return r.aheadRig.Run(ctx, cmd)
	}
	r.seeks.Add(1)
	_, err := cmd.Stdout.Write(r.exact)
	return err
}

const ownKey = core.LocalTrickplayCachePrefix + "film"

type ownRig struct {
	*aheadRig
	runner        *ownRunner
	own, playing  atomic.Bool // the file may be used at all, and now
	fetched, asks atomic.Int32
	rested        atomic.Int64 // when the files have rested, in Unix nanoseconds
}

func inOwnBubble(t *testing.T, fetch bool, change func(*ThumbOptions), test func(*testing.T, *ownRig)) {
	t.Helper()
	r := &ownRig{runner: &ownRunner{exact: grayJPEG(t, 120)}}
	r.own.Store(true)
	r.playing.Store(true)
	inAheadBubble(t, func(o *ThumbOptions) {
		r.aheadRig = o.Runner.(*aheadRig)
		r.runner.aheadRig = r.aheadRig
		o.Runner = r.runner
		o.PreviewInput = func(_ context.Context, input string) (string, func(), error) { return input, func() {}, nil }
		o.Ahead.Own = func(string) (string, bool, time.Duration) {
			r.asks.Add(1)
			if !r.own.Load() {
				return "", false, 0
			}
			return ownKey, r.playing.Load(), max(0, time.Duration(r.rested.Load()-time.Now().UnixNano()))
		}
		o.Ahead.Held = func(string) (func(time.Duration) bool, bool) {
			return func(time.Duration) bool { return true }, false
		}
		if fetch {
			o.Ahead.Fetch = func(context.Context, string, time.Duration) (int, error) { r.fetched.Add(1); return 0, nil }
		}
		if change != nil {
			change(o)
		}
	}, func(t *testing.T, _ *aheadRig) { test(t, r) })
}

func (r *ownRig) film(t *testing.T, duration time.Duration) core.TrickplaySource {
	src := r.source(ownKey, duration)
	src.LocalLifetime = t.Context()
	keyframesEvery(&src, 30*time.Second) // several marks show the same one
	return src
}

func TestOwnAheadMakesWholeMinutes(t *testing.T) {
	for _, fetch := range []bool{false, true} {
		inOwnBubble(t, fetch, nil, func(t *testing.T, r *ownRig) {
			src := r.film(t, 6*time.Minute)
			r.report(src, 170*time.Second)
			r.through()
			r.through()
			r.made("around the viewer", 180, 120, 240, 60, 300, 0)
			if frames := r.frames(src.ReleaseID); len(frames) != 6 {
				t.Errorf("%d pictures kept, want one a minute", len(frames))
			}
			if r.fetched.Load() != 0 || r.runner.seeks.Load() != 0 {
				t.Errorf("%d fetches and %d seeks", r.fetched.Load(), r.runner.seeks.Load())
			}
			r.thumbs.LeaveTrickplayAhead(src.ReleaseID)
			if r.working() || r.saved(src.ReleaseID) != 6 {
				t.Errorf("%d pictures saved, want 6", r.saved(src.ReleaseID))
			}
		})
	}
}

func TestOwnAheadStaysAway(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*ThumbOptions)
		before func(*ownRig)
	}{
		{"not wired", func(o *ThumbOptions) { o.Ahead.Own = nil }, nil},
		{"not known, or over", nil, func(r *ownRig) { r.own.Store(false) }},
		{"switched off", func(o *ThumbOptions) { o.Ahead.Spacing = 0 }, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inOwnBubble(t, true, tc.change, func(t *testing.T, r *ownRig) {
				if tc.before != nil {
					tc.before(r)
				}
				src := r.film(t, 3*time.Minute)
				r.report(src, 0)
				if r.working() || r.thumbs.TrickplayAheadOwn(src.InputURL) != "" {
					t.Error("the worker follows the file")
				}
				if tc.name == "switched off" && r.asks.Load() != 0 {
					t.Error("asked about the file with the setting off")
				}
				r.made("for such a file")
			})
		})
	}
}

func TestOwnAheadGivesWay(t *testing.T) {
	inOwnBubble(t, false, nil, func(t *testing.T, r *ownRig) {
		src := r.film(t, 2*time.Minute)
		r.playing.Store(false)
		r.report(src, 0)
		time.Sleep(time.Minute)
		r.made("while paused")
		r.set(func() { r.hold = true })
		r.playing.Store(true)
		r.until("a picture in work", 100*time.Millisecond, func() bool { return r.now().holds == 1 })
		r.playing.Store(false)
		time.Sleep(2 * aheadWatch)
		synctest.Wait()
		if r.now().active != 0 || len(r.frames(src.ReleaseID)) != 0 {
			t.Error("a pause left the picture in work")
		}
		r.playing.Store(true)
		r.through()
		r.made("after the pause", 0, 0, 60)
	})
}

// After an error nothing goes back to the file for the rest of the play, and
// what is made is saved.
func TestOwnAheadLeavesABadFile(t *testing.T) {
	inOwnBubble(t, false, nil, func(t *testing.T, r *ownRig) {
		src := r.film(t, 10*time.Minute)
		looked := 0
		src.Current = func() bool { looked++; return true }
		r.report(src, 0)
		r.until("two pictures", 100*time.Millisecond, func() bool { return len(r.frames(ownKey)) == 2 })
		r.own.Store(false)
		time.Sleep(time.Minute)
		if r.working() || r.saved(ownKey) != 2 {
			t.Errorf("%d pictures saved, want 2", r.saved(ownKey))
		}
		asks, was := r.asks.Load(), looked
		time.Sleep(time.Hour)
		if r.asks.Load() != asks || looked != was {
			t.Error("the worker still looks at the file")
		}
	})
}

// A file that rests in the middle of a picture has not failed.
func TestOwnAheadComesBackAfterARest(t *testing.T) {
	var tries atomic.Int32
	inOwnBubble(t, false, func(o *ThumbOptions) {
		open := o.Ahead.HeldInput
		o.Ahead.HeldInput = func(ctx context.Context, input string, at time.Duration) (string, func(), error) {
			if tries.Add(1) <= 2*aheadGiveUp {
				return "", nil, core.ErrPreviewBusy
			}
			return open(ctx, input, at)
		}
	}, func(t *testing.T, r *ownRig) {
		src := r.film(t, 2*time.Minute)
		r.report(src, 0)
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		r.made("after the rests", 0, 60)
	})
}

// Whoever points still gets each ten-second mark exactly. The worker's
// pictures stand for their own marks only, whoever asks for them and also after
// a restart.
func TestOwnAheadLeavesPointingExact(t *testing.T) {
	for _, restored := range []bool{false, true} {
		inOwnBubble(t, false, nil, func(t *testing.T, r *ownRig) {
			src := r.film(t, 200*time.Second)
			again := func() {
				if restored {
					r.thumbs.LeaveTrickplayAhead(ownKey)
					r.working()
					r.pushOut()
				}
				r.report(src, 0)
				r.through()
				r.through()
			}
			r.report(src, 0)
			r.through()
			r.through()
			again()
			sheet := func() core.TrickplaySheetSnapshot {
				snap, ok := r.thumbs.TrickplaySheetSnapshot(ownKey, src.Info.Duration, 0, 10)
				if !ok {
					t.Fatal("no title")
				}
				return snap
			}
			there := func(snap core.TrickplaySheetSnapshot) (out []int) {
				for i, cell := range snap.Cells {
					if len(cell) != 0 {
						out = append(out, i)
					}
				}
				return out
			}
			onlyMinutes := func(when string) {
				t.Helper()
				if snap := sheet(); snap.Drawn || !snap.Fallback || !slices.Equal(there(snap), []int{0, 6}) {
					t.Errorf("%s, restored %v: drawn %v with %v", when, restored, snap.Drawn, there(snap))
				}
			}
			onlyMinutes("made ahead")
			point := src
			point.Request = &core.TrickplayRequest{Start: time.Minute, Slots: 1, Pointed: true}
			r.thumbs.RequestTrickplay(t.Context(), point)
			synctest.Wait()
			onlyMinutes("after pointing at 1:00")
			again()
			onlyMinutes("after pointing at 1:00 and again")
			time.Sleep(aheadAnnounce + aheadIdle) // apps hear of new pictures once a minute
			synctest.Wait()
			state, _ := r.thumbs.TrickplayState(ownKey, 200*time.Second)
			if want := []byte{0x41, 0x10, 0x04}; !bytes.Equal(state.Slots, want) {
				t.Errorf("offers %x, want %x", state.Slots, want)
			}
			if _, ok := r.thumbs.TrickplayFrame(ownKey, 70*time.Second); ok || r.runner.seeks.Load() != 0 {
				t.Error("another mark's picture for 1:10, or a picture made twice")
			}
			r.request(src, 70*time.Second)
			if frame, _ := r.thumbs.TrickplayFrame(ownKey, 70*time.Second); !bytes.Equal(frame, r.runner.exact) || r.runner.seeks.Load() != 1 {
				t.Errorf("1:10 is not exact after %d seeks", r.runner.seeks.Load())
			}
			src.Request = &core.TrickplayRequest{Slots: 10}
			r.thumbs.RequestTrickplay(t.Context(), src)
			r.until("the sheet", 10*time.Millisecond, func() bool { return r.thumbs.isIdle(ownKey) })
			snap := sheet()
			if r.runner.seeks.Load() != 8 || !snap.Drawn || snap.Fallback {
				t.Errorf("%d seeks for a sheet, want the seven missing marks: %v", r.runner.seeks.Load()-1, there(snap))
			}
			for i, cell := range snap.Cells {
				if exact := bytes.Equal(cell, r.runner.exact); exact != (i%6 != 0) {
					t.Errorf("mark %d exact: %v", i, exact)
				}
			}
		})
	}
}

func storedIndex(t *testing.T, until time.Duration) []byte {
	t.Helper()
	var frames []BIFFrame
	for at := time.Duration(0); at < until; at += 2 * time.Second {
		frames = append(frames, BIFFrame{Time: at, JPEG: grayJPEG(t, 80)})
	}
	index, err := MarshalBIF(frames)
	if err != nil {
		t.Fatal(err)
	}
	return index
}

func TestOwnAheadUsesStoredPreviews(t *testing.T) {
	const duration = 5 * time.Minute
	for _, tc := range []struct {
		name  string
		until time.Duration
		want  []int
	}{{"whole title", duration, nil}, {"first half", 3 * time.Minute, []int{240}}} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "index-sd.bif")
			if err := os.WriteFile(path, storedIndex(t, tc.until), 0o600); err != nil {
				t.Fatal(err)
			}
			inOwnBubble(t, true, func(o *ThumbOptions) {
				o.StoredPreview = func(string) string { t.Error("looked for without the limits"); return "" }
				o.Ahead.Stored = func(context.Context, string) (string, error) { return path, nil }
			}, func(t *testing.T, r *ownRig) {
				src := r.film(t, duration)
				r.report(src, 0)
				r.through()
				r.through()
				r.made("beside the stored ones", tc.want...)
			})
		})
	}
}

// An index that another program makes later replaces what was made ahead, also
// what an earlier play has saved.
func TestOwnAheadGivesWayToALaterIndex(t *testing.T) {
	for _, restart := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "index-sd.bif")
		stored := func() string { return path }
		inOwnBubble(t, false, func(o *ThumbOptions) {
			o.StoredPreview = func(string) string { return stored() }
			o.Ahead.Stored = func(context.Context, string) (string, error) { return stored(), nil }
		}, func(t *testing.T, r *ownRig) {
			src := r.film(t, 2*time.Minute)
			r.report(src, 0)
			r.through()
			r.through()
			r.made("without an index", 0, 60)
			if err := os.WriteFile(path, storedIndex(t, 2*time.Minute), 0o600); err != nil {
				t.Fatal(err)
			}
			if restart {
				r.thumbs.LeaveTrickplayAhead(ownKey)
				r.working()
				r.pushOut()
				r.report(src, 0)
				r.through()
				r.through()
			} else {
				r.request(src, 70*time.Second)
			}
			frames := r.frames(ownKey)
			for at := time.Duration(0); at < 2*time.Minute; at += 10 * time.Second {
				if !bytes.Equal(frames[at], grayJPEG(t, 80)) {
					t.Errorf("restart %v: the picture for %v is not the stored one", restart, at)
				}
			}
			r.made("beside the index")
			if r.runner.seeks.Load() != 0 {
				t.Error("a picture was made that is stored")
			}
		})
	}
}

// The worker's question about a stored preview can hang with the file. Whoever
// points doesn't wait for it.
func TestPointingPassesAHangingLookup(t *testing.T) {
	asked := make(chan struct{})
	inOwnBubble(t, false, func(o *ThumbOptions) {
		o.StoredPreview = func(string) string { return "" }
		o.Ahead.Stored = func(ctx context.Context, _ string) (string, error) {
			close(asked)
			<-ctx.Done()
			return "", ctx.Err()
		}
	}, func(t *testing.T, r *ownRig) {
		src := r.film(t, 2*time.Minute)
		r.report(src, 0)
		<-asked
		start := time.Now()
		r.request(src, 70*time.Second)
		if frame, _ := r.thumbs.TrickplayFrame(ownKey, 70*time.Second); len(frame) == 0 || time.Since(start) > time.Second {
			t.Errorf("pointing took %v", time.Since(start))
		}
		r.through()
	})
}

// While local files rest, streamed titles go on. A read of the file delays them
// only while it lasts, and the next one comes as soon as the rest is over.
func TestOwnAheadRestsAlone(t *testing.T) {
	const read, rest = 2 * time.Second, 18 * time.Second
	type picture struct {
		at  time.Time
		own bool
	}
	for _, both := range []bool{false, true} {
		var made []picture
		var r *ownRig
		inOwnBubble(t, true, func(o *ThumbOptions) {
			open := o.Ahead.HeldInput
			o.Ahead.HeldInput = func(ctx context.Context, input string, at time.Duration) (string, func(), error) {
				own := input == "http://127.0.0.1/"+ownKey
				made = append(made, picture{time.Now(), own})
				if own {
					time.Sleep(read)
					r.rested.Store(time.Now().Add(rest).UnixNano())
				}
				return open(ctx, input, at)
			}
		}, func(t *testing.T, rig *ownRig) {
			r = rig
			r.report(r.film(t, 5*time.Minute), 0)
			if both {
				r.report(r.source("streamed", 30*time.Minute), 0)
			}
			time.Sleep(5 * (read + rest + 10*time.Second))
			synctest.Wait()
			var last time.Time
			files, between := 0, 0
			for _, p := range made {
				if !p.own {
					between++
					continue
				}
				if files++; files > 1 {
					// A streamed picture in work and the decoder's rest may come first.
					gap, late := p.at.Sub(last), time.Duration(0)
					if both {
						late = (1 + aheadRest) * time.Second
					}
					if gap < read+rest || gap > read+rest+late {
						t.Errorf("both %v: %v between two pictures, want %v", both, gap, read+rest)
					}
					if both && between < 2 {
						t.Errorf("%d streamed pictures while the file rested", between)
					}
				}
				last, between = p.at, 0
			}
			if files != 5 {
				t.Errorf("both %v: %d pictures of the file, want 5", both, files)
			}
		})
	}
}

// The owner of the bytes hears which minutes still need a picture, also after a
// restart, and a file that can't be asked for a stored preview gets its own.
func TestOwnAheadTellsWhatIsMissing(t *testing.T) {
	var told [][]time.Duration
	here := time.Minute
	inOwnBubble(t, false, func(o *ThumbOptions) {
		o.StoredPreview = func(string) string { return "" }
		o.Ahead.Stored = func(context.Context, string) (string, error) { return "", errors.ErrUnsupported }
		o.Ahead.Missing = func(_ string, minutes []time.Duration) { told = append(told, slices.Sorted(slices.Values(minutes))) }
		o.Ahead.Held = func(string) (func(time.Duration) bool, bool) {
			return func(at time.Duration) bool { return at == here }, false
		}
	}, func(t *testing.T, r *ownRig) {
		src := r.film(t, 3*time.Minute)
		expect := func(when string, want ...time.Duration) {
			t.Helper()
			if len(told) == 0 || !slices.Equal(told[len(told)-1], want) {
				t.Errorf("%s: %v, want %v", when, told, want)
			}
		}
		r.report(src, 0)
		r.through()
		r.made("what is here", 60)
		expect("after a picture", 0, 2*time.Minute)
		r.thumbs.LeaveTrickplayAhead(ownKey)
		r.working()
		r.pushOut()
		told, here = nil, 2*time.Minute
		r.report(src, 0)
		r.through()
		r.made("after a restart", 120)
		expect("after a restart", 0)
	})
}
