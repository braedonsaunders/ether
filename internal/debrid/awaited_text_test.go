package debrid

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// After a jump the picture asks TorBox for one piece after the other, and once the server
// was asked often, only four requests a second go out. The text of that place is awaited
// by a person as well: it takes turns with the picture, and few of them.
func TestAwaitedTextTakesTurnsWithThePicture(t *testing.T) {
	const size = 2000 * testBlock
	for name, tc := range map[string]struct {
		mark func(context.Context) context.Context
		most int // requests for its window; 0 for any number
	}{
		"text":                        {core.WithAwaitedTextRun, 4},
		"subtitles that are pictures": {core.WithSubtitleWindowRead, 0},
		"somebody else's film":        {nil, 0},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, size, "torbox")
			h.cacheEverywhere(testHash)
			cfg := h.svc.Config()
			cfg.ReadAheadChunks, cfg.ChunkBytes = -1, 8*testBlock
			h.svc.UpdateConfig(cfg)
			raw, err := h.svc.Acquire(t.Context(), torrentRelease("text"))
			if err != nil {
				t.Fatal(err)
			}
			pl, _ := DecodePayload(raw)
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": pl.URL})
			}))
			defer api.Close()
			h.svc.entryByID(pl.Provider).p = fixtureTorBox(api.URL)
			e := newFixtureEngine(h.svc, EngineOptions{Cache: newMemCache(), BlockSize: testBlock, HedgeDelay: -1, Logger: h.svc.log})
			defer e.Close()
			src, err := e.Open(t.Context(), "text", raw)
			if err != nil {
				t.Fatal(err)
			}
			defer src.Close()

			// The server was asked often in the last minute.
			host := &torBoxMediaHost{changed: make(chan struct{})}
			for range torBoxFreeRequests {
				host.sent = append(host.sent, torBoxRequest{at: time.Now()})
			}
			key := strings.Split(urlHost(pl.URL), ":")[0]
			e.torBoxMedia.mu.Lock()
			e.torBoxMedia.hosts = map[string]*torBoxMediaHost{key: host}
			e.torBoxMedia.mu.Unlock()

			reader := src.(interface {
				readAtContexter
				core.PrefetchReaderAt
			})
			second, err := e.Open(t.Context(), "text", raw)
			if err != nil {
				t.Fatal(err)
			}
			defer second.Close()
			other := second.(readAtContexter)
			// Three connections of the picture ask at once, each for its next piece.
			watching, stop := context.WithCancel(t.Context())
			for lane := range int64(3) {
				go func() {
					for off := lane * 300 * testBlock; watching.Err() == nil; off += 8 * testBlock {
						_, _ = reader.ReadAtContext(watching, make([]byte, testBlock), off)
					}
				}()
			}
			for len(mediaRanges(h.media)) < 6 {
				time.Sleep(10 * time.Millisecond)
			}
			begin := len(mediaRanges(h.media))
			const text, window = 1500 * testBlock, 96 * testBlock
			buf := make([]byte, window)
			read := window
			if tc.most == 0 {
				read = 12 * testBlock
			}
			for off := 0; off < read; off += 3 * testBlock {
				var err error
				if tc.mark == nil {
					_, err = other.ReadAtContext(t.Context(), buf[off:off+3*testBlock], int64(text+off))
				} else {
					_, err = reader.ReadAtPrefetchContext(tc.mark(t.Context()), buf[off:off+3*testBlock], int64(text+off))
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			end := len(mediaRanges(h.media))
			stop()
			ours, picture, before := 0, 0, 0
			for _, r := range mediaRanges(h.media)[begin:end] {
				var from, to int64
				if _, err := fmt.Sscanf(r[strings.Index(r, "bytes="):], "bytes=%d-%d", &from, &to); err != nil {
					t.Fatal(err)
				}
				if from >= text && from < text+window {
					ours++
					continue
				}
				picture++
				if ours == 0 {
					before++
				}
			}
			t.Logf("%d requests, the picture %d, %d of them before the first", ours, picture, before)
			if before > 3 || ours == 0 {
				t.Errorf("it waited for %d requests of the picture", before)
			}
			if tc.most > 0 && ours > tc.most {
				t.Errorf("%d requests, want at most %d", ours, tc.most)
			}
			if picture < ours {
				t.Errorf("the picture got %d turns beside %d", picture, ours)
			}
		})
	}
}

// Without a disk cache a file has a few blocks in memory. A server that sends at once
// must not push out what the text's slow reader or the picture hasn't read yet.
func TestAwaitedTextFitsInMemoryBesideThePicture(t *testing.T) {
	r := newEngineRig(t, 2000*testBlock, -1) // the last 32 MiB stay in memory anyway
	r.eng.cache = nil
	cfg := r.svc.Config()
	cfg.ReadAheadChunks, cfg.ChunkBytes = -1, 16*testBlock
	r.svc.UpdateConfig(cfg)
	src, err := r.eng.Open(t.Context(), r.rel.ID, r.pl)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	reader := src.(interface {
		readAtContexter
		core.PrefetchReaderAt
	})
	const text, blocks = 600, 96
	watching, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for n := int64(0); watching.Err() == nil && n < 500; n++ {
			_, _ = reader.ReadAtContext(watching, make([]byte, testBlock), n*testBlock)
			time.Sleep(2 * time.Millisecond)
		}
	}()
	for n := int64(text); n < text+blocks; n++ {
		if _, err := reader.ReadAtPrefetchContext(core.WithAwaitedTextRun(t.Context()), make([]byte, testBlock), n*testBlock); err != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond) // the converter takes its time
	}
	stop()
	<-done
	asked := map[int64]int{}
	for _, rng := range mediaRanges(r.media) {
		var from, to int64
		if _, err := fmt.Sscanf(rng[strings.Index(rng, "bytes="):], "bytes=%d-%d", &from, &to); err != nil {
			t.Fatal(err)
		}
		for n := from / testBlock; n <= to/testBlock; n++ {
			asked[n]++
		}
	}
	for part, span := range map[string][2]int64{"text": {text, text + blocks}, "picture": {0, 500}} {
		twice := 0
		for n := span[0]; n < span[1]; n++ {
			if asked[n] > 1 {
				twice++
			}
		}
		if twice > 0 {
			t.Errorf("%d blocks of the %s were asked for twice", twice, part)
		}
	}
	t.Logf("%d requests", len(mediaRanges(r.media)))
}

// A film that is closed gives the text's place back, and a request that ends just after
// that doesn't fill it again.
func TestAClosedFilmKeepsNoText(t *testing.T) {
	r := newEngineRig(t, 2000*testBlock, -1)
	r.eng.cache = nil
	src, err := r.eng.Open(t.Context(), r.rel.ID, r.pl)
	if err != nil {
		t.Fatal(err)
	}
	f := src.(*httpSource).f
	kept := func() bool {
		f.bmu.Lock()
		defer f.bmu.Unlock()
		return f.text != nil
	}
	ctx := core.WithAwaitedTextRun(t.Context())
	late := func() {
		f.publish(ctx, 700, &blockFlight{done: make(chan struct{}), data: make([]byte, testBlock)}, fetchPrefetch)
	}
	if late(); !kept() {
		t.Fatal("the text of an open film isn't kept")
	}
	if err := src.Close(); err != nil {
		t.Fatal(err)
	}
	if kept() {
		t.Error("the closed film still has it")
	}
	if late(); kept() {
		t.Error("a late request filled it again")
	}
}
