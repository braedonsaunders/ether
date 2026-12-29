package debrid

import (
	"context"
	"fmt"
	"slices"
	"testing"
)

// A piece left in the cache by an earlier visit, or by a preview picture, doesn't make a
// jump to it reading on: what was being read ahead at the old place ends. Going back a
// little, or forward over pieces that are all here, is reading on.
func TestJumpOntoStoredPieceIsAJump(t *testing.T) {
	for name, tc := range map[string]struct {
		from, count int64 // stored before the film is opened
		to          int64
		jump        bool
	}{
		"far, nothing stored":            {to: 1500, jump: true},
		"far, one piece stored":          {from: 1500, count: 1, to: 1500, jump: true},
		"far, a few pieces stored":       {from: 1498, count: 6, to: 1500, jump: true},
		"back, just read":                {to: 6},
		"forward, all between them here": {from: 12, count: 30, to: 35},
	} {
		t.Run(name, func(t *testing.T) {
			r := newEngineRig(t, 2048*testBlock, -1)
			if tc.count > 0 {
				if err := r.eng.Prefetch(t.Context(), r.rel.ID, r.pl, tc.from*testBlock, tc.count*testBlock); err != nil {
					t.Fatal(err)
				}
			}
			src, err := r.eng.Open(t.Context(), r.rel.ID, r.pl)
			if err != nil {
				t.Fatal(err)
			}
			defer src.Close()
			s, buf := src.(*httpSource), make([]byte, testBlock)
			read := func(i int64) {
				t.Helper()
				if _, err := s.ReadAtContext(t.Context(), buf, i*testBlock); err != nil {
					t.Fatal(err)
				}
			}
			for i := range int64(12) {
				read(i)
			}
			s.mu.Lock()
			old := s.raCtx
			s.mu.Unlock()
			read(tc.to)
			if ended := old.Err() != nil; ended != tc.jump {
				t.Errorf("reading ahead at the old place ended = %t, want %t", ended, tc.jump)
			}
		})
	}
}

// The sound of a film can lie far from its picture, and a player can have a reader for
// each. Read at two places in turn, neither is a jump: what is read ahead at both stays.
func TestTwoPlacesInTurnAreNoJumps(t *testing.T) {
	for name, stored := range map[string]int64{"nothing stored": 0, "the second place stored": 60} {
		t.Run(name, func(t *testing.T) {
			r := newEngineRig(t, 2048*testBlock, -1)
			const second = 1500
			if stored > 0 {
				if err := r.eng.Prefetch(t.Context(), r.rel.ID, r.pl, second*testBlock, stored*testBlock); err != nil {
					t.Fatal(err)
				}
			}
			src, err := r.eng.Open(t.Context(), r.rel.ID, r.pl)
			if err != nil {
				t.Fatal(err)
			}
			defer src.Close()
			s, buf := src.(*httpSource), make([]byte, testBlock)
			for n := range int64(40) {
				for _, place := range []int64{100, second} {
					s.mu.Lock()
					ahead := s.raCtx
					s.mu.Unlock()
					// A player is slower than what is being fetched for it.
					waitFor(t, "what is under way", func() bool {
						s.f.bmu.Lock()
						defer s.f.bmu.Unlock()
						return len(s.f.flights) == 0
					})
					if _, err := s.ReadAtContext(t.Context(), buf, (place+n)*testBlock); err != nil {
						t.Fatal(err)
					}
					if n > 1 && ahead.Err() != nil {
						t.Fatalf("reading piece %d ended what was read ahead", place+n)
					}
				}
			}
		})
	}
}

// A request that should be long ends at a piece that is already here. It used not to be
// sent at all, so the pieces before that one stayed a hole until the player stood at them.
func TestReadAheadFetchesUpToAStoredPiece(t *testing.T) {
	r := newEngineRig(t, 256*testBlock, -1)
	if err := r.eng.Prefetch(t.Context(), r.rel.ID, r.pl, 103*testBlock, testBlock); err != nil {
		t.Fatal(err)
	}
	src, err := r.eng.Open(t.Context(), r.rel.ID, r.pl)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	f := src.(*httpSource).f
	ctx := context.WithValue(f.ctx, refillBatchKey{}, int64(8))
	fl, started := f.startRun(ctx, 100, 8, fetchReadAhead, false)
	if !started {
		t.Fatal("nothing was asked for")
	}
	<-fl.done
	if want := fmt.Sprintf("bytes=%d-%d", 100*testBlock, 103*testBlock-1); fl.err != nil || !slices.Contains(mediaRanges(r.media), want) {
		t.Fatalf("asked for %v (%v), want %s", mediaRanges(r.media), fl.err, want)
	}
}
