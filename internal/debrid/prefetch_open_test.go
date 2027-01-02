package debrid

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestCheckReleasePrefetchesTailIntoCacheAndDeduplicates(t *testing.T) {
	const size = 8 << 20
	r := newEngineRig(t, size, -1)
	ok, err := r.eng.CheckRelease(context.Background(), r.rel.ID, r.pl)
	if !ok || err != nil {
		t.Fatalf("CheckRelease: ok=%v err=%v", ok, err)
	}
	firstTail := int((size - tailPrefetchBytes) / testBlock)
	lastTail := int((size - 1) / testBlock)
	waitFor(t, "tail prefetch after CheckRelease", func() bool {
		return r.cache.Has(r.rel.ID, firstTail) && r.cache.Has(r.rel.ID, lastTail)
	})
	r.eng.wg.Wait()
	before := r.media.requests.Load()

	// Repeat CheckRelease (cached-head path) and Open must not re-fetch the tail.
	if ok, err := r.eng.CheckRelease(context.Background(), r.rel.ID, r.pl); !ok || err != nil {
		t.Fatalf("second CheckRelease: ok=%v err=%v", ok, err)
	}
	src, err := r.eng.Open(core.WithExplicitPlay(context.Background()), r.rel.ID, r.pl)
	if err != nil {
		t.Fatal(err)
	}
	if err := src.Close(); err != nil {
		t.Fatal(err)
	}
	r.eng.wg.Wait()
	// Only the 1-byte cached-head verification range GET should have run.
	if got := r.media.requests.Load() - before; got != 1 {
		t.Fatalf("repeat CheckRelease + Open issued %d media requests, want 1 (ranges=%v)", got, mediaRanges(r.media))
	}
}

func TestOpenPlaybackPrefetchesTailIntoCacheAndDeduplicates(t *testing.T) {
	const size = 8 << 20
	r := newEngineRig(t, size, -1)
	playCtx := core.WithExplicitPlay(context.Background())
	src, err := r.eng.Open(playCtx, r.rel.ID, r.pl)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	firstTail := int((size - tailPrefetchBytes) / testBlock)
	lastTail := int((size - 1) / testBlock)
	waitFor(t, "tail prefetch after Open", func() bool {
		return r.cache.Has(r.rel.ID, firstTail) && r.cache.Has(r.rel.ID, lastTail)
	})
	r.eng.wg.Wait()
	before := r.media.requests.Load()

	src2, err := r.eng.Open(playCtx, r.rel.ID, r.pl)
	if err != nil {
		t.Fatal(err)
	}
	if err := src2.Close(); err != nil {
		t.Fatal(err)
	}
	r.eng.wg.Wait()
	if got := r.media.requests.Load() - before; got != 0 {
		t.Fatalf("second Open issued %d extra media requests, want 0 (ranges=%v)", got, mediaRanges(r.media))
	}
}

func TestTailPrefetchSkipsSmallAndCompressedZipFiles(t *testing.T) {
	t.Run("small file", func(t *testing.T) {
		r := newEngineRig(t, pinnedHeadBytes, -1)
		src, err := r.eng.Open(core.WithExplicitPlay(context.Background()), r.rel.ID, r.pl)
		if err != nil {
			t.Fatal(err)
		}
		if err := src.Close(); err != nil {
			t.Fatal(err)
		}
		r.eng.wg.Wait()
		if got := r.media.requests.Load(); got != 0 {
			t.Fatalf("small file Open issued %d unsolicited range GETs: %v", got, mediaRanges(r.media))
		}
		if ok, err := r.eng.CheckRelease(context.Background(), r.rel.ID, r.pl); !ok || err != nil {
			t.Fatalf("small file CheckRelease: ok=%v err=%v", ok, err)
		}
		r.eng.wg.Wait()
		if got := r.media.requests.Load(); got != 1 {
			t.Fatalf("small file CheckRelease issued %d range GETs, want 1 head GET: %v", got, mediaRanges(r.media))
		}
	})

	t.Run("compressed zip", func(t *testing.T) {
		const size = 8 << 20
		r := newEngineRig(t, size, -1)
		p, err := DecodePayload(r.pl)
		if err != nil {
			t.Fatal(err)
		}
		p.Zip = &ZipMember{OuterSize: size, DataOffset: 0, CompSize: size, Method: 8}
		src, err := r.eng.Open(core.WithExplicitPlay(context.Background()), r.rel.ID, p.Encode())
		if err != nil {
			t.Fatal(err)
		}
		if err := src.Close(); err != nil {
			t.Fatal(err)
		}
		r.eng.wg.Wait()
		if got := r.media.requests.Load(); got != 0 {
			t.Fatalf("compressed zip Open issued %d unsolicited range GETs: %v", got, mediaRanges(r.media))
		}
	})
}

func TestEngineCloseWaitsForInFlightTailPrefetch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const size = 8 << 20
		const url = "https://media.example/movie.mkv"
		svc := NewService(config.Debrid{}, Options{})
		defer svc.Close()
		// Cancelling the source lets the prefetch worker leave an HTTP flight.
		// Hold the worker itself at its first tail block instead.
		disk := &stalledDebridReadCache{memCache: newMemCache(), part: -1,
			hasPart: (size - tailPrefetchBytes) / testBlock, checking: make(chan struct{}), check: make(chan struct{})}
		eng := NewEngine(svc, EngineOptions{Cache: disk, BlockSize: testBlock, HedgeDelay: -1})
		defer eng.Close()
		unblock := sync.OnceFunc(func() { close(disk.check) })
		defer unblock()

		var request context.Context
		client := &http.Client{Transport: deliveryTransport(func(req *http.Request) (*http.Response, error) {
			request = req.Context()
			<-req.Context().Done()
			return nil, req.Context().Err()
		})}
		svc.direct.init()
		svc.direct.primary, svc.direct.hedge = client, client
		open := func(id string, size int64) core.MediaSource {
			p := Payload{Key: id, Kind: KindHTTP, URL: url, Link: url, Path: "movie.mkv", Size: size}
			src, err := eng.Open(core.WithExplicitPlay(t.Context()), id, p.Encode())
			if err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			return src
		}
		src := open("held", size)
		select {
		case <-disk.checking:
		default:
			t.Fatal("tail cache lookup did not start")
		}
		if err := src.Close(); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if got := eng.openFiles["held"]; got != 1 {
			t.Fatalf("tail worker holds %d references, want 1", got)
		}

		// Leave a second source open so only Engine.Close cancels its HTTP read.
		active := open("active", 2*size) // its tail misses the held block
		if request == nil || request.Err() != nil {
			t.Fatal("tail HTTP request did not start")
		}
		closed := make(chan error, 1)
		go func() { closed <- eng.Close() }()
		synctest.Wait()
		if request.Err() == nil {
			t.Fatal("engine did not cancel the tail request")
		}
		select {
		case <-closed:
			t.Fatal("engine closed before the tail worker returned")
		default:
		}
		if err := active.Close(); err != nil {
			t.Fatal(err)
		}
		unblock()
		if err := <-closed; err != nil {
			t.Fatal(err)
		}
		if got := len(eng.openFiles); got != 0 {
			t.Fatalf("openFiles still holds %d entries after Close", got)
		}
	})
}
