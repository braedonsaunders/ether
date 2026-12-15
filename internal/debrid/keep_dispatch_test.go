package debrid

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func (f *lifecycleAccount) nodes(remote bool) (*Service, *Service) {
	if !remote {
		s := f.service(nil, nil)
		return s, s
	}
	db := store.OpenTest(f.t)
	hub := clusterbus.NewHub()
	return f.service(db, hub.Node("a")), f.service(db, hub.Node("b"))
}

func (f *lifecycleAccount) evidence(s *Service, want time.Time) {
	t := f.t
	t.Helper()
	e := s.active()[0]
	if s.db == nil {
		e.api.mu.Lock()
		at := e.api.keepSends[testHash]
		e.api.mu.Unlock()
		if !at.Equal(want) {
			t.Fatalf("local dispatch %v, want %v", at, want)
		}
		return
	}
	var token string
	var at int64
	if err := s.db.QueryRow(`SELECT claimed_by,claimed_at FROM debrid_torrents WHERE provider_id=? AND info_hash=?`, e.config().ID, testHash).Scan(&token, &at); err != nil {
		t.Fatal(err)
	}
	if want.IsZero() {
		if token != "" || at != 0 {
			t.Fatalf("claim retained %q at %d", token, at)
		}
	} else if !strings.HasPrefix(token, "sent/keep/") || at != want.Unix() {
		t.Fatalf("cluster dispatch %q at %d, want %d", token, at, want.Unix())
	}
}

// Model loss of an ID independently of the dispatch. Never remove a
// reconciliation answer, a claim or a negative verdict to make a retry work.
func (f *lifecycleAccount) loseID(s *Service) {
	e := s.active()[0]
	ctx := f.t.Context()
	key := answerKey{hash: testHash}
	if e.api.answer(ctx, key, f.clock.now()).torrentID != "" {
		e.api.writeAnswer(ctx, key, learnedAnswer{}, f.clock.now())
	}
	s.forgetTorrent(ctx, e.config().ID, testHash)
}

func TestKeepDispatchWindow(t *testing.T) {
	for _, kind := range lifecycleKinds {
		states := []string{"pending", "invisible", "terminal", "failure", "503"}
		switch kind {
		case "realdebrid":
			states = append(states, "private")
		case "torbox":
			states = append(states, "throttle", "server-error")
		case "torrin":
			states = append(states, "failed")
		}
		for i, state := range states {
			if state == "terminal" && kind == "premiumize" {
				continue
			}
			for _, side := range []string{"local", "cluster"} {
				t.Run(kind+"/"+state+"/"+side, func(t *testing.T) {
					f := newLifecycle(t, kind, state)
					a, b := f.nodes(side == "cluster")
					start := f.clock.now()
					if state == "private" {
						a.active()[0].api.writeAnswer(t.Context(), answerKey{hash: testHash}, learnedAnswer{verdict: answerCached}, start)
					}
					if err := f.run(core.WithKeepAdd(t.Context()), a); err == nil || f.adds.Load() != 1 {
						t.Fatalf("first add: %v, sent %d", err, f.adds.Load())
					}
					answer := lifecycleAnswer(a)
					if i < 4 {
						if want := replayResults[kind][i].answer; answer != want {
							t.Fatalf("Keep changed the provider answer: got %q want %q", answer, want)
						}
					} else if strings.HasPrefix(answer, "pending/") {
						t.Fatalf("unexpected pending ID %q after %s", answer, state)
					}
					f.evidence(a, start)
					play := core.WithExplicitPlay(t.Context())
					// Finding an ID is not success. A later transient failure must
					// leave the original send guarded even after the ID disappears.
					f.clock.add(70 * time.Second)
					f.listed.Store(true)
					f.state.Store("failure")
					if err := f.run(play, b); err == nil || errors.Is(err, core.ErrPreparing) || f.adds.Load() != 1 {
						t.Fatalf("failed adoption: %v, sent %d", err, f.adds.Load())
					}
					f.evidence(b, start)
					f.loseID(b)
					f.listed.Store(false)
					f.state.Store("invisible")
					f.clock.add(100 * time.Second)
					if err := f.run(play, b); !errors.Is(err, core.ErrSourceUnavailable) || errors.Is(err, core.ErrPreparing) || f.adds.Load() != 1 {
						t.Fatalf("invisible retry: %v, sent %d", err, f.adds.Load())
					}
					f.evidence(b, start)
					f.clock.add(12 * time.Second)
					f.state.Store("ready")
					if kind == "premiumize" {
						f.state.Store("pending")
					}
					err := f.run(play, b)
					if f.adds.Load() != 2 || kind != "premiumize" && err != nil {
						t.Fatalf("after expiry: %v, sent %d", err, f.adds.Load())
					}
				})
			}
		}
	}
}

func TestKeepDispatchSettlement(t *testing.T) {
	for _, kind := range lifecycleKinds {
		for _, state := range []string{"reject", "cleanup", "ready", "adopt", "local adoption"} {
			adopt := state == "adopt" || state == "local adoption"
			// Streams and transfers have no removable torrent. A Premiumize
			// hit uses directdl without an add. Debridge cannot adopt by ID.
			if (state == "cleanup" && (kind == "debridge" || kind == "premiumize")) ||
				(state == "ready" && kind == "premiumize") || (adopt && kind == "debridge") {
				continue
			}
			t.Run(kind+"/"+state, func(t *testing.T) {
				first := state
				if adopt {
					first = "failure"
				}
				f := newLifecycle(t, kind, first)
				a, b := f.nodes(state != "local adoption")
				start := f.clock.now()
				err := f.run(core.WithKeepAdd(t.Context()), a)
				if (err == nil) != (state == "ready") || f.adds.Load() != 1 {
					t.Fatalf("first result %v, sent %d", err, f.adds.Load())
				}
				if state == "cleanup" && f.removes.Load() != 1 {
					t.Fatalf("cleanup calls %d", f.removes.Load())
				}
				if adopt {
					f.evidence(a, start)
					f.clock.add(70 * time.Second)
					f.state.Store("ready")
					f.listed.Store(true)
					if err := f.run(core.WithExplicitPlay(t.Context()), b); err != nil || f.adds.Load() != 1 {
						t.Fatalf("adoption %v, sent %d", err, f.adds.Load())
					}
				}
				f.evidence(a, time.Time{})
				if state == "adopt" {
					// The original node must also resume beta behavior after a
					// different owner succeeds and the ID is subsequently lost.
					f.clock.add(70 * time.Second)
					f.loseID(a)
					f.listed.Store(false)
					if kind == "premiumize" {
						f.state.Store("pending")
					}
					err := f.run(core.WithExplicitPlay(t.Context()), a)
					if f.adds.Load() != 2 {
						t.Fatal("still guarded after remote success", err)
					}
				} else {
					e := a.active()[0]
					e.api.mu.Lock()
					_, held := e.api.keepSends[testHash]
					e.api.mu.Unlock()
					if held {
						t.Fatal("local marker survived settlement")
					}
				}
			})
		}
	}
}

func TestKeepDebridgeRelink(t *testing.T) {
	for _, side := range []string{"local", "cluster"} {
		t.Run(side, func(t *testing.T) {
			f := newLifecycle(t, "debridge", "invisible")
			a, b := f.nodes(side == "cluster")
			a.setKnown(t.Context(), "account", testHash, testHash, true)
			p := Payload{InfoHash: testHash, TorrentID: testHash, Path: "Film.mkv", Size: 2000000000, Kind: "debridge", Provider: "account"}
			relink := func(ctx context.Context, s *Service) error { _, err := s.relink(ctx, s.active()[0], p); return err }
			if err := relink(core.WithKeepAdd(t.Context()), a); err == nil {
				t.Fatal("unexpected link")
			}
			play := core.WithExplicitPlay(t.Context())
			f.state.Store("ready")
			if err := relink(play, b); !errors.Is(err, core.ErrSourceUnavailable) {
				t.Fatal("relink", err)
			}
			if err := f.run(play, b); !errors.Is(err, core.ErrSourceUnavailable) || f.adds.Load() != 1 {
				t.Fatalf("acquire %v, sent %d", err, f.adds.Load())
			}
			f.clock.add(keepSendWindow + time.Second)
			if err := relink(play, b); err != nil || f.adds.Load() != 2 {
				t.Fatalf("expired relink %v, sent %d", err, f.adds.Load())
			}
		})
	}
}

func TestPluginPlaybackSerializes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &lifecycleAccount{t: t, kind: "plugin", clock: newClock()}
		f.state.Store("ready")
		s := f.service(nil, nil)
		p := s.active()[0].p.(*lifecyclePlugin)
		p.gate = make(chan struct{})
		p.entered = make(chan string, 2)
		run := func() {
			if err := f.run(core.WithExplicitPlay(t.Context()), s); err != nil {
				t.Error(err)
			}
		}
		go run()
		synctest.Wait()
		go run()
		synctest.Wait()
		if len(p.entered) != 1 {
			t.Error("second plugin call bypassed first")
		}
		close(p.gate)
		synctest.Wait()
		if len(p.entered) != 2 || <-p.entered != "" || <-p.entered != "77" || f.adds.Load() != 1 {
			t.Error("plugin did not reuse the first ID")
		}
	})
}
