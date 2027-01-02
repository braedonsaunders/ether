package debrid

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/ramcache"
)

// TestHeldEngineFiles: an open stream renews only as it was opened. A held
// payload shares the engine file of another only when both name the same
// recorded item; an ordinary payload never shares it, whichever is opened
// first and whichever link lives longer. Ordinary payloads share one file
// per release, as before.
func TestHeldEngineFiles(t *testing.T) {
	now := time.Now()
	ordinary := Payload{Kind: config.DebridRealDebrid, Provider: "rd", TorrentID: "1", FileID: "4", InfoHash: testHash, Key: "k", Path: "a/film.mkv", Size: 1 << 30, URL: "https://cdn.invalid/a"}
	held := ordinary
	held.Held, held.HeldAccount = true, accountFingerprint(config.DebridRealDebrid, "key-a")
	with := func(p Payload, change func(*Payload)) Payload { change(&p); return p }
	for _, row := range []struct {
		name  string
		a, b  Payload
		share bool
	}{
		{"held and ordinary, the same item", held, ordinary, false},
		{"held and ordinary, another account's item", held, with(ordinary, func(p *Payload) { p.Provider, p.TorrentID = "rd2", "9" }), false},
		{"held twice", held, held, true},
		{"held on two accounts", held, with(held, func(p *Payload) { p.HeldAccount = accountFingerprint(config.DebridRealDebrid, "key-b") }), false},
		{"held as two items", held, with(held, func(p *Payload) { p.TorrentID = "2" }), false},
		{"held in two folders", held, with(held, func(p *Payload) { p.Path = "b/film.mkv" }), false},
		{"ordinary twice, two items", ordinary, with(ordinary, func(p *Payload) { p.TorrentID = "2" }), true},
	} {
		for _, order := range []struct {
			name          string
			first, second Payload
		}{{"in order", row.a, row.b}, {"reversed", row.b, row.a}} {
			for _, later := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/%s/second link later=%t", row.name, order.name, later), func(t *testing.T) {
					svc := NewService(config.Debrid{}, Options{})
					defer svc.Close()
					eng := NewEngine(svc, EngineOptions{Inner: &fakeInner{}, Cache: newMemCache(), BlockSize: testBlock, Logger: svc.log})
					defer eng.Close()
					order.first.Expires, order.second.Expires = now.Add(3*time.Hour), now.Add(2*time.Hour)
					if later {
						order.second.Expires = now.Add(4 * time.Hour)
					}
					var files []*remoteFile
					for _, p := range []Payload{order.first, order.second, order.first} {
						f, err := eng.acquireFile(t.Context(), "rel", p.Encode())
						if err != nil {
							t.Fatal(err)
						}
						defer eng.releaseFile(f)
						files = append(files, f)
					}
					if (files[0] == files[1]) != row.share {
						t.Errorf("shared %t", files[0] == files[1])
					}
					if files[0] != files[2] {
						t.Error("a stream in use was displaced")
					}
					if eng.openFiles["rel"] != 3 {
						t.Errorf("the release counts %d open files", eng.openFiles["rel"])
					}
					if row.share {
						return
					}
					for i, want := range []Payload{order.first, order.second} {
						got, _ := files[i].payload()
						if got.Held != want.Held || got.HeldAccount != want.HeldAccount || got.Provider != want.Provider || got.TorrentID != want.TorrentID || got.Path != want.Path {
							t.Errorf("stream %d opened as held=%t %s/%s renews as held=%t %s/%s", i+1, want.Held, want.Provider, want.TorrentID, got.Held, got.Provider, got.TorrentID)
						}
					}
				})
			}
		}
	}
}

// heldReaders runs readers that all ask for a new link of one held stream at
// once. The first reaches the provider and waits there; meanwhile runs with
// the others waiting behind it. It returns what each got, the first one's
// first, and the requests sent.
func heldReaders(t *testing.T, readers int, answer lookupAnswer, meanwhile func(*remoteFile, context.CancelFunc)) (links []string, errs []error, sent int32) {
	fx := heldFixtures()[0] // Real-Debrid
	allowed := heldOnce(fx.allowed)
	for req := range allowed {
		allowed[req] = 100
	}
	answers := fx.answers(heldScenario("ready"), "ready")
	var hold atomic.Bool
	arrived, release := make(chan struct{}), make(chan struct{})
	s, e, requests := heldTestService(t, fx.kind, allowed, answers, func(r *http.Request) bool {
		if hold.CompareAndSwap(true, false) {
			close(arrived)
			<-release
			if answer.status < 0 {
				<-r.Context().Done() // it never answers
			}
		}
		return false
	})
	rel, item := heldRelease()
	item.ProviderID, item.CredentialFP = e.config().ID, e.accountFP()
	data, err := s.OpenHeld(t.Context(), rel, item)
	if err != nil {
		t.Fatal(err)
	}
	eng := NewEngine(s, EngineOptions{Inner: &fakeInner{}, Cache: newMemCache(), BlockSize: testBlock, Logger: s.log, Now: s.now})
	defer eng.Close()
	f, err := eng.acquireFile(t.Context(), rel.ID, data)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.releaseFile(f)
	_, gen := f.payload()
	opened := requests.Load()
	answers["GET /torrents/info/7"] = answer
	hold.Store(true)
	links, errs = make([]string, readers), make([]error, readers)
	var wg sync.WaitGroup
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	read := func(ctx context.Context, i int) {
		wg.Go(func() {
			p, _, err := f.link(ctx, true, gen)
			links[i], errs[i] = p.URL, err
		})
	}
	read(ctx, 0)
	<-arrived
	for i := 1; i < readers; i++ {
		read(t.Context(), i)
	}
	synctest.Wait()
	if meanwhile != nil {
		meanwhile(f, cancel)
		synctest.Wait()
	}
	close(release)
	wg.Wait()
	return links, errs, requests.Load() - opened
}

// Several readers wait for one renewal. When it fails they all have its
// answer; none of them asks the provider the same again at once.
func TestHeldRenewalFailsOnce(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer lookupAnswer
	}{
		{"odd answer", lookupAnswer{200, `<html>`}},
		{"server error", lookupAnswer{500, `{}`}},
		{"gone", lookupAnswer{404, `{"error":"unknown_ressource","error_code":7}`}},
		{"no answer in time", lookupAnswer{status: -1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				_, errs, sent := heldReaders(t, 5, tc.answer, nil)
				for i, err := range errs {
					if !errors.Is(err, ErrHeldUnavailable) || err.Error() != errs[0].Error() {
						t.Errorf("reader %d: %v", i, err)
					}
				}
				if sent != 1 {
					t.Errorf("%d requests, want 1", sent)
				}
			})
		})
	}
	// A reader that gives up says nothing about the item: the next asks.
	t.Run("the first reader leaves", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			_, errs, sent := heldReaders(t, 3, lookupAnswer{200, `<html>`}, func(_ *remoteFile, leave context.CancelFunc) { leave() })
			if !errors.Is(errs[0], context.Canceled) || errors.Is(errs[1], context.Canceled) || errors.Is(errs[2], context.Canceled) || sent != 2 {
				t.Errorf("%d requests: %v", sent, errs)
			}
		})
	})
}

// Another open of the item brings a newer link while a renewal runs. The
// renewal fails; its reader, and those that wait, go on with the newer link.
func TestHeldRenewalFailsBesideNewerLink(t *testing.T) {
	const newer = "https://cdn.rd.invalid/newer"
	synctest.Test(t, func(t *testing.T) {
		links, errs, sent := heldReaders(t, 3, lookupAnswer{200, `<html>`}, func(f *remoteFile, _ context.CancelFunc) {
			p, _ := f.payload()
			p.URL, p.Expires = newer, p.Expires.Add(time.Hour)
			f.adopt(p)
		})
		for i, err := range errs {
			if err != nil || links[i] != newer {
				t.Errorf("reader %d: link %q: %v", i, links[i], err)
			}
		}
		if sent != 1 {
			t.Errorf("%d requests, want 1", sent)
		}
	})
}

// Files of one base name and size with other bytes: neither stream gets the
// other's blocks, from memory or from disk, whichever read first. The same
// kept file is read once.
func TestHeldBlocksAreItsOwn(t *testing.T) {
	const size = 5*testBlock + 7
	otherHash := strings.Repeat("cd", 20)
	for _, tc := range []struct {
		name   string
		change func(ordinary, second *Payload)
		same   bool
	}{
		{"another torrent", func(_, p *Payload) { p.InfoHash = otherHash }, false},
		{"another folder", func(_, p *Payload) { p.Path = "Extras/" + p.Name() }, false},
		{"an ordinary stream", func(_, p *Payload) { p.Held = false }, false},
		{"the same file", func(_, _ *Payload) {}, true},
		{"the same file on another account", func(_, p *Payload) { p.HeldAccount, p.TorrentID = "another", "99" }, true},
	} {
		for _, store := range []string{"memory", "disk"} {
			for _, reversed := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/reversed=%t", tc.name, store, reversed), func(t *testing.T) {
					r := newEngineRig(t, size, -1)
					opts := EngineOptions{Inner: r.inner, HedgeDelay: -1, BlockSize: testBlock, Logger: r.svc.log, Now: r.svc.now}
					if store == "disk" {
						opts.Cache = newMemCache()
					} else {
						opts.MemoryCache = ramcache.New()
					}
					first, err := DecodePayload(r.pl)
					if err != nil {
						t.Fatal(err)
					}
					first.Held, first.HeldAccount, first.HeldChoice, first.InfoHash = true, "account", &HeldChoice{}, testHash
					second := first
					tc.change(&first, &second)
					// The memory every stream shares is keyed by release and tag.
					if same := first.fileTag() == second.fileTag(); same != tc.same {
						t.Errorf("one tag: %t", same)
					}
					other := newMediaServer(t, size)
					if !tc.same {
						for i := range other.data {
							other.data[i] ^= 0xff
						}
					}
					second.URL = other.issue("second")
					// The provider knows one file, the first server's. A server that cannot be
					// reached has to be an error, not that file by a new link.
					provider := r.provs[first.Provider]
					provider.mu.Lock()
					clear(provider.cached)
					provider.mu.Unlock()
					if err := provider.Remove(t.Context(), first.TorrentID); err != nil {
						t.Fatal(err)
					}
					type stream struct {
						p Payload
						m *mediaServer
					}
					streams := []stream{{first, r.media}, {second, other}}
					if reversed {
						streams[0], streams[1] = streams[1], streams[0]
					}
					eng := newFixtureEngine(r.svc, opts)
					defer func() { eng.Close() }()
					for i, s := range append(streams, streams[0]) {
						asked := s.m.requests.Load()
						if store == "disk" { // nothing left but the disk
							eng.Close()
							eng = newFixtureEngine(r.svc, opts)
						}
						src, err := eng.Open(t.Context(), r.rel.ID, s.p.Encode())
						if err != nil {
							t.Fatal(err)
						}
						defer src.Close()
						got := readAll(t, src)
						if !bytes.Equal(got, s.m.data) {
							t.Fatalf("stream %d has another file's bytes", i+1)
						}
						if f := src.(*httpSource).f; store == "disk" { // the last blocks are written beside the reading
							for idx := range int64(size/testBlock + 1) {
								if err := f.awaitWrite(t.Context(), idx); err != nil {
									t.Fatal(err)
								}
							}
						}
						// Both stay on the disk, each in a part of its own.
						if i > 0 && s.m.requests.Load() > asked && (tc.same || i == 2) && store == "disk" {
							t.Errorf("stream %d is fetched again", i+1)
						}
					}
				})
			}
		}
	}
}

// The tag of an ordinary file is as it was: blocks on disk stay good.
func TestOrdinaryFileTagUnchanged(t *testing.T) {
	p := Payload{Path: "A/Film.mkv", Size: 1000, InfoHash: testHash, TorrentID: "1"}
	if got := fmt.Sprintf("%x", p.fileTag()); got != "b91fca50ed454f23" {
		t.Errorf("tag %s", got)
	}
}

// A film that was stored whole before it was kept is not there as the kept file: a
// kept play still learns of the account's pause at once, also when it has read the
// beginning. So it is the other way round.
func TestHeldFilmStoredAsAnotherFile(t *testing.T) {
	s, cache := NewService(config.Debrid{}, Options{}), newMemCache()
	e := NewEngine(s, EngineOptions{Inner: &fakeInner{}, Cache: cache, BlockSize: testBlock, Logger: s.log})
	defer e.Close()
	ordinary := Payload{InfoHash: testHash, TorrentID: "1", Path: "A/Film.mkv", Size: 2*testBlock + 10}
	held := ordinary
	held.Held = true
	for i, id := range []string{"ordinary first", "kept first"} {
		first, second := ordinary, held
		if i == 1 {
			first, second = held, ordinary
		}
		for blocks := 1; blocks <= 6; blocks++ {
			p, at := first, blocks-1
			if blocks > 3 {
				p, at = second, blocks-4
			}
			f := e.newFile(id, p)
			f.diskPut(t.Context(), int64(at), make([]byte, f.blockLen(int64(at))))
			if one, other := e.isStored(id, first), e.isStored(id, second); one != (blocks >= 3) || other != (blocks == 6) {
				t.Errorf("%s, %d blocks: whole %t, and the other file %t", id, blocks, one, other)
			}
		}
	}
}

// TestHeldSpeedSample: the speed test asks for its link the ordinary way,
// so it never takes a held payload as its sample.
func TestHeldSpeedSample(t *testing.T) {
	e := newEntry(config.DebridProvider{ID: "rd", Kind: config.DebridRealDebrid, APIKey: "key"}, 4)
	p := Payload{Provider: "rd", Kind: config.DebridRealDebrid, TorrentID: "1"}
	e.rememberSpeedSample(obsTime, "a", p)
	p.Held = true
	e.rememberSpeedSample(obsTime.Add(time.Minute), "b", p)
	if e.lastSpeedSample.id != "a" {
		t.Errorf("sample %q", e.lastSpeedSample.id)
	}
}

// TestHeldOrdinaryLease: a held and an ordinary stream of one item keep its
// streaming lease while either is open, in both orders.
func TestHeldOrdinaryLease(t *testing.T) {
	base := Payload{Kind: config.DebridRealDebrid, Provider: "rd", TorrentID: "1", InfoHash: testHash, Key: "k", Path: "a/film.mkv", Size: 1 << 30, URL: "https://cdn.invalid/a", Expires: time.Now().Add(time.Hour)}
	for _, heldFirst := range []bool{true, false} {
		svc := NewService(config.Debrid{}, Options{})
		eng := NewEngine(svc, EngineOptions{Inner: &fakeInner{}, Cache: newMemCache(), BlockSize: testBlock, Logger: svc.log})
		first, second := base, base
		first.Held, second.Held = heldFirst, !heldFirst
		second.Expires = base.Expires.Add(time.Hour)
		f1, err := eng.acquireFile(context.Background(), "rel", first.Encode())
		if err != nil {
			t.Fatal(err)
		}
		f2, err := eng.acquireFile(context.Background(), "rel", second.Encode())
		if err != nil {
			t.Fatal(err)
		}
		key := leaseKey{"rd", "1"}
		if !eng.openTorrents()[key] {
			t.Errorf("held first=%t: no lease with both open", heldFirst)
		}
		eng.releaseFile(f2)
		if !eng.openTorrents()[key] {
			t.Errorf("held first=%t: the lease went while the first stream is open", heldFirst)
		}
		eng.releaseFile(f1)
		if eng.openTorrents()[key] {
			t.Errorf("held first=%t: a lease outlives both streams", heldFirst)
		}
		eng.Close()
		svc.Close()
	}
}

// TestHeldTakesUpNothing: opening a held payload neither takes up a
// pending removal of its item nor counts as a play trial.
func TestHeldTakesUpNothing(t *testing.T) {
	for _, held := range []bool{true, false} {
		svc := NewService(config.Debrid{}, Options{})
		key := removalKey{account: svc.accountOf("rd"), id: "1"}
		pending := &pendingRemoval{}
		svc.pendingRemovals = map[removalKey]*pendingRemoval{key: pending}
		svc.reusePlayTrial(context.Background(), Payload{Provider: "rd", TorrentID: "1", Held: held}, false)
		if taken := pending.taken.Load(); taken == held {
			t.Errorf("held=%t: taken up=%t", held, taken)
		}
		svc.Close()
	}
}
