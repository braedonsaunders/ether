package debrid

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/diskroom"
)

// heldCache writes nothing before it is let go.
type heldCache struct {
	*memCache
	let chan struct{}
}

func (c heldCache) Put(id string, seg int, data []byte) error {
	<-c.let
	return c.memCache.Put(id, seg, data)
}

// The server's answer goes on to its reader while the disk holds every write, and when
// it has no room for another one. No block is asked for twice.
func TestAnAnswerDoesNotWaitForTheCacheDisk(t *testing.T) {
	const blocks = 8
	for _, tc := range []struct {
		name string
		full bool
		kept int
	}{{"writes hang", false, blocks}, {"no room", true, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			r := newEngineRig(t, blocks*testBlock, -1)
			cache, room := heldCache{r.cache, make(chan struct{})}, diskroom.New(r.svc.log)
			r.eng.cache, r.eng.diskRoom = cache, room
			if tc.full {
				defer room.Try(1 << 40)()
			}
			src, err := r.eng.Open(t.Context(), r.rel.ID, r.pl)
			if err != nil {
				t.Fatal(err)
			}
			if got := readAll(t, src); !bytes.Equal(got, r.media.data) {
				t.Fatal("not the bytes of the film")
			}
			if n := r.cache.puts.Load(); n != 0 {
				t.Fatalf("%d blocks were stored by a disk that stands still", n)
			}
			if n := r.eng.Stats().BlocksFetched; n != blocks {
				t.Errorf("%d blocks were fetched for %d", n, blocks)
			}
			close(cache.let)
			src.Close()
			if err := r.eng.Close(); err != nil {
				t.Fatal(err)
			}
			if n := r.cache.puts.Load(); n != int64(tc.kept) {
				t.Errorf("%d blocks were stored, want %d", n, tc.kept)
			}
		})
	}
}

// What is fetched only to be kept waits for room and is done once it is on the disk. A
// player who wants the same film meanwhile doesn't wait.
func TestAPrefetchThatWaitsForTheDiskHoldsUpNoPlayer(t *testing.T) {
	const blocks = 8
	r := newEngineRig(t, blocks*testBlock, -1)
	room := diskroom.New(r.svc.log)
	r.eng.diskRoom = room
	free := room.Try(1 << 40)
	done := make(chan error, 1)
	go func() { done <- r.eng.DurablePrefetch(t.Context(), r.rel.ID, r.pl, 0, blocks*testBlock) }()
	for r.eng.Stats().BlocksFetched == 0 {
		select {
		case err := <-done:
			t.Fatalf("ended (%v) without a place on the disk", err)
		default:
		}
	}
	src, err := r.eng.Open(t.Context(), r.rel.ID, r.pl)
	if err != nil {
		t.Fatal(err)
	}
	if got := readAll(t, src); !bytes.Equal(got, r.media.data) {
		t.Fatal("not the bytes of the film")
	}
	src.Close()
	select {
	case err := <-done:
		t.Fatalf("ended (%v) before anything was stored", err)
	default:
	}
	free()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for i := range blocks {
		if !r.cache.Has(r.rel.ID, i) {
			t.Errorf("block %d is not stored", i)
		}
	}
}

// The disk never has room again. Whatever fetched the first blocks of a film, a person
// who wants the later ones of the same request gets them.
func TestNobodyWaitsForRoomInAnotherRun(t *testing.T) {
	const blocks = 8
	for _, tc := range []struct {
		name string
		mode fetchMode
		ctx  func(context.Context) context.Context
	}{
		{"the check of Play", fetchDurable, func(ctx context.Context) context.Context { return ctx }},
		{"the tail", fetchPrefetch, func(ctx context.Context) context.Context {
			return context.WithValue(ctx, tailPrefetchKey{}, true)
		}},
		{"an encoder's range", fetchPrefetch, core.WithEncoderWarm},
		{"a preload", fetchPrefetch, withKeepOnly},
		{"a reserve", fetchPrefetch, func(ctx context.Context) context.Context {
			return withKeepOnly(core.WithReadOrigin(ctx, "playback.reserve", "resume"))
		}},
	} {
		for _, reader := range []fetchMode{fetchUrgent, fetchMetadata} {
			t.Run(tc.name+", "+reader.String(), func(t *testing.T) {
				r := newEngineRig(t, blocks*testBlock, -1)
				room := diskroom.New(r.svc.log)
				r.eng.diskRoom = room
				defer room.Try(1 << 40)()
				src, err := r.eng.Open(t.Context(), r.rel.ID, r.pl)
				if err != nil {
					t.Fatal(err)
				}
				defer src.Close()
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute) // only against hanging
				defer cancel()
				f := src.(*httpSource).f
				f.startRun(tc.ctx(ctx), 0, blocks, tc.mode, false)
				for i := range int64(blocks) {
					b, err := f.block(ctx, i, reader, 1, nil, nil)
					if err != nil || !bytes.Equal(b, r.media.data[i*testBlock:(i+1)*testBlock]) {
						t.Fatalf("block %d: %d bytes, %v", i, len(b), err)
					}
				}
			})
		}
	}
}
