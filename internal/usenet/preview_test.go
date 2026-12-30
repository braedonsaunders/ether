package usenet

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

// openConns gives the pool n open, idle connections.
func openConns(t *testing.T, p *pool, n int) {
	t.Helper()
	conns := holdConns(t, p, n)
	for _, c := range conns {
		p.put(c, core.PriorityLive)
	}
}

func holdConns(t *testing.T, p *pool, n int) []*Conn {
	t.Helper()
	conns := make([]*Conn, n)
	for i := range conns {
		c, err := p.get(t.Context(), core.PriorityLive)
		if err != nil {
			t.Fatal(err)
		}
		conns[i] = c
	}
	return conns
}

func always() error { return nil }

func articleCommands(s *nntptest.Server) (n int) {
	for _, verb := range []string{"BODY", "STAT", "HEAD", "ARTICLE", "GROUP"} {
		n += s.Stats().Commands[verb]
	}
	return n
}

// hangingBodies makes the server stop in the middle of these articles.
func hangingBodies(s *nntptest.Server, prefix string) {
	s.SetFault(func(cmd, arg string) nntptest.Fault {
		if cmd == "BODY" && len(arg) >= len(prefix) && arg[:len(prefix)] == prefix {
			return nntptest.Fault{BodyDelay: time.Hour}
		}
		return nntptest.Fault{}
	})
}

// Whatever happens to a picture's article, an account on which it would cost
// something hears nothing of it.
func TestPreviewArticleNeverAsksAPaidAccount(t *testing.T) {
	const ordinary, block, metered, none = 0, 1, 2, -1
	accounts := []struct {
		name string
		has  []int
		twin int // the ordinary account is there a second time, marked as paid, so many ports further
	}{
		{"ordinary", []int{ordinary}, none},
		{"ordinary and block", []int{ordinary, block}, none},
		{"ordinary and paid by the gigabyte", []int{ordinary, metered}, none},
		{"block alone", []int{block}, none},
		{"paid by the gigabyte alone", []int{metered}, none},
		{"mixed", []int{metered, block, ordinary}, none},
		{"one account twice", []int{ordinary}, 0},
		{"one account on two ports", []int{ordinary}, 1},
		{"one account on two ports, the paid entry switched off", []int{ordinary}, 2},
	}
	type rig struct {
		f         *Fetcher
		s         []*nntptest.Server
		providers []config.UsenetProvider
	}
	paid := func(r *rig) {
		for i := range r.providers {
			r.providers[i].Metered = true
		}
		r.f.Update(r.providers)
	}
	events := []struct {
		name string
		do   func(t *testing.T, r *rig) error // the outcome where the ordinary account is there alone
		sent int                              // BODY commands it gets
	}{
		{"it is there", func(t *testing.T, r *rig) error {
			data, _, _, err := r.f.PreviewArticle(t.Context(), "a@x", []string{"g"}, always)
			if err == nil && len(data) != 5000 {
				t.Errorf("%d bytes", len(data))
			}
			return err
		}, 1},
		{"after all have new connections", func(t *testing.T, r *rig) error {
			r.f.Redial()
			for _, p := range r.f.order() {
				if p.cfg.ID != "twin" {
					openConns(t, p, 2)
				}
			}
			_, _, _, err := r.f.PreviewArticle(t.Context(), "a@x", nil, always)
			return err
		}, 1},
		{"it is missing", func(t *testing.T, r *rig) error {
			_, _, _, err := r.f.PreviewArticle(t.Context(), "gone@x", nil, always)
			if r.f.misses.get("<gone@x>") != nil {
				t.Error("the miss is remembered")
			}
			if errors.Is(err, core.ErrArticleMissing) {
				err = nil
			}
			return err
		}, 1},
		{"a play found it missing before", func(t *testing.T, r *rig) error {
			for _, p := range r.f.order() {
				if !p.paid() {
					r.f.noteMissing("<a@x>", p)
				}
			}
			_, _, _, err := r.f.PreviewArticle(t.Context(), "a@x", nil, always)
			if errors.Is(err, core.ErrArticleMissing) {
				err = nil
			}
			return err
		}, 0},
		{"the connection breaks", func(t *testing.T, r *rig) error {
			r.s[ordinary].SetFault(func(cmd, arg string) nntptest.Fault { return nntptest.Fault{Drop: cmd == "BODY"} })
			for range 3 {
				_, _, _, err := r.f.PreviewArticle(t.Context(), "a@x", nil, always)
				if err == nil {
					return errors.New("read from a broken connection")
				}
			}
			return nil
		}, 1},
		{"it costs from the choice of the group on", func(t *testing.T, r *rig) error {
			for _, s := range r.s {
				s.SetFault(func(cmd, _ string) nntptest.Fault {
					if cmd == "GROUP" {
						return nntptest.Fault{Delay: 100 * time.Millisecond}
					}
					return nntptest.Fault{}
				})
			}
			time.AfterFunc(50*time.Millisecond, func() { paid(r) })
			_, _, _, err := r.f.PreviewArticle(t.Context(), "a@x", []string{"g"}, always)
			time.Sleep(time.Second)
			if err == nil {
				return errors.New("read after the account began to cost")
			}
			return nil
		}, 0},
		{"it costs from the middle on", func(t *testing.T, r *rig) error {
			hangingBodies(r.s[ordinary], "a@x")
			got := make(chan error, 1)
			go func() {
				_, _, _, err := r.f.PreviewArticle(t.Context(), "a@x", nil, always)
				got <- err
			}()
			synctest.Wait()
			started := time.Now()
			paid(r)
			err := <-got
			if took := time.Since(started); took > previewTimeLeast {
				t.Errorf("it went on for %v", took)
			}
			if err == nil {
				return errors.New("read to the end")
			}
			if _, _, _, err := r.f.PreviewArticle(t.Context(), "b@x", nil, always); err == nil {
				return errors.New("and another one")
			}
			return nil
		}, 1},
	}
	for _, a := range accounts {
		for _, ev := range events {
			t.Run(a.name+"/"+ev.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r := &rig{}
					for range 3 {
						s := nntptest.Start(t, nntptest.Options{Pipe: true})
						addSeg(t, s, "a@x", randData(1, 5000))
						addSeg(t, s, "b@x", randData(2, 5000))
						r.s = append(r.s, s)
					}
					for _, i := range a.has {
						p := r.s[i].Provider(fmt.Sprint(i), 6)
						p.Backfill, p.Metered = i == block, i == metered
						r.providers = append(r.providers, p)
					}
					free := a.twin == none
					if a.twin != none {
						p := r.s[ordinary].Provider("twin", 6)
						p.Metered = true
						p.Port += a.twin
						p.Enabled = a.twin < 2
						r.providers = append(r.providers, p)
					}
					r.f = newFetcher(t, r.providers, Options{DialContext: nntptest.Dialer(r.s...), UseGroup: true, KeepAlive: -1})
					for _, p := range r.f.order() {
						if p.cfg.ID != "twin" || a.twin == 0 {
							openConns(t, p, 2) // nothing is easier than to ask
						}
					}
					free = free && (a.has[0] == ordinary || len(a.has) == 3)
					before := []int{articleCommands(r.s[0]), articleCommands(r.s[1]), articleCommands(r.s[2])}
					body := r.s[ordinary].Stats().Commands["BODY"]
					err := ev.do(t, r)
					for i, s := range r.s {
						if n := articleCommands(s) - before[i]; n > 0 && (i != ordinary || !free) {
							t.Errorf("an account that costs got %d commands: %v", n, s.Stats().Commands)
						}
					}
					if !free {
						return
					}
					if err != nil {
						t.Error(err)
					}
					if n := r.s[ordinary].Stats().Commands["BODY"] - body; n != ev.sent {
						t.Errorf("%d BODY commands, want %d", n, ev.sent)
					}
				})
			})
		}
	}
}

// Only what is left over is borrowed, nothing is dialled for it, and it goes back as
// it was.
func TestPreviewArticleBorrows(t *testing.T) {
	const keepsTwo = "both are old, but the pool keeps so many"
	for _, tc := range []struct {
		name             string
		size, idle, busy int
		before           func(*testing.T, *nntptest.Server, *Fetcher, *pool)
		reads            bool
	}{
		{"nothing is open", 10, 0, 0, nil, false},
		{"the only idle one", 10, 1, 0, nil, false},
		{"the only idle one of many", 10, 1, 5, nil, false},
		{"another one stays idle", 10, 2, 0, nil, true},
		{"and two places", 10, 2, 7, nil, true},
		{"only the place kept for a play is left", 10, 2, 8, nil, false},
		{"a small account", 3, 2, 0, nil, true},
		{"too small an account", 2, 2, 0, nil, false},
		{"both are due to be closed", 10, 2, 0, func(_ *testing.T, _ *nntptest.Server, _ *Fetcher, p *pool) {
			time.Sleep(p.o.IdleTimeout + time.Second)
		}, false},
		{"the one that would stay is due to be closed", 10, 2, 0, func(t *testing.T, _ *nntptest.Server, _ *Fetcher, p *pool) {
			time.Sleep(p.o.IdleTimeout + time.Second)
			p.mu.Lock()
			p.idle[1].idleSince = time.Now()
			p.mu.Unlock()
		}, false},
		{keepsTwo, 10, 2, 0, func(_ *testing.T, _ *nntptest.Server, _ *Fetcher, p *pool) {
			time.Sleep(2 * p.o.IdleTimeout) // others are closed by then
		}, true},
		{"a play waits", 10, 2, 0, func(t *testing.T, _ *nntptest.Server, _ *Fetcher, p *pool) {
			p.sem.mu.Lock()
			p.sem.waiters[core.PriorityLive].PushBack(&semWaiter{ready: make(chan struct{})})
			p.sem.mu.Unlock()
		}, false},
		{"a play was refused a connection, two are idle", 10, 0, 0, func(t *testing.T, s *nntptest.Server, f *Fetcher, p *pool) {
			refusePlay(t, s, p, 5, 2)
		}, true},
		{"a play was refused a connection, one is idle", 10, 0, 0, func(t *testing.T, s *nntptest.Server, f *Fetcher, p *pool) {
			refusePlay(t, s, p, 5, 1)
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := nntptest.Start(t, nntptest.Options{Pipe: true})
				addSeg(t, s, "a@x", randData(1, 20_000))
				o := Options{DialContext: s.Dial, KeepAlive: -1, IdleTimeout: time.Hour}
				if tc.name == keepsTwo {
					o.KeepAlive, o.MinIdle = 24*time.Hour, 2
				}
				f := newFetcher(t, []config.UsenetProvider{s.Provider("p", tc.size)}, o)
				p := poolFor(t, f, "p")
				openConns(t, p, tc.idle+tc.busy)
				conns := holdConns(t, p, tc.busy)
				defer func() {
					for _, c := range conns {
						p.put(c, core.PriorityLive)
					}
				}()
				if tc.before != nil {
					tc.before(t, s, f, p)
				}
				type state struct {
					conn  *Conn
					since time.Time
				}
				look := func() (idle []state, live int) {
					p.mu.Lock()
					defer p.mu.Unlock()
					for _, c := range p.idle {
						idle = append(idle, state{c, c.idleSince})
					}
					return idle, p.live
				}
				time.Sleep(time.Second)
				before, live := look()
				free, accepted := p.sem.available(core.PriorityLive, time.Time{}), s.Stats().Accepted
				_, _, cost, err := f.PreviewArticle(t.Context(), "a@x", nil, always)
				if (err == nil) != tc.reads || cost.Requests > 0 != tc.reads {
					t.Errorf("cost %+v, err %v", cost, err)
				}
				if err != nil && core.SourceRetryAt(err).IsZero() {
					t.Errorf("no time for the next look: %v", err)
				}
				if n := s.Stats().Accepted - accepted; n != 0 {
					t.Errorf("%d dials", n)
				}
				after, now := look()
				if !slices.Equal(after, before) || now != live || p.sem.available(core.PriorityLive, time.Time{}) != free {
					t.Errorf("idle %v of %d before, %v of %d after", before, live, after, now)
				}
			})
		})
	}
}

// Who finds no idle connection dials, whether a picture has one or not.
func TestPreviewArticleIsWaitedForByNobody(t *testing.T) {
	readers := map[string]func(context.Context, *pool) (*Conn, error){
		"a play":         func(ctx context.Context, p *pool) (*Conn, error) { return p.get(ctx, core.PriorityLive) },
		"its read-ahead": func(ctx context.Context, p *pool) (*Conn, error) { return p.get(ctx, core.PriorityReadahead) },
		"the first article of a play": func(ctx context.Context, p *pool) (*Conn, error) {
			if !p.sem.TryAcquire(core.PriorityLive) {
				return nil, errors.New("no place")
			}
			return p.startupConn(ctx, core.PriorityLive, false)
		},
		"a second try for a slow article": func(ctx context.Context, p *pool) (*Conn, error) {
			if !p.reserveHedge(0, false) {
				return nil, errors.New("not allowed")
			}
			defer p.bodyWG.Done() // as startHedge does
			_, _, err := p.hedgeBody(ctx, "a@x", nil)
			return nil, err
		},
	}
	for name, read := range readers {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := nntptest.Start(t, nntptest.Options{Pipe: true})
				addSeg(t, s, "a@x", randData(1, 20_000))
				addSeg(t, s, "hang@x", randData(1, 20_000))
				hangingBodies(s, "hang")
				f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 6)}, Options{DialContext: s.Dial, KeepAlive: -1})
				p := poolFor(t, f, "p")
				openConns(t, p, 2)
				go func() { _, _, _, _ = f.PreviewArticle(t.Context(), "hang@x", nil, always) }()
				synctest.Wait()
				conns := holdConns(t, p, 1)
				started := time.Now()
				c, err := read(t.Context(), p)
				if took := time.Since(started); err != nil || took != 0 || s.Stats().Accepted != 3 {
					t.Errorf("%v after %v, %d connections", err, took, s.Stats().Accepted)
				}
				if c != nil {
					conns = append(conns, c)
				}
				for _, c := range conns {
					p.put(c, core.PriorityLive)
				}
			})
		})
	}
	t.Run("a play that may not dial yet", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := nntptest.Start(t, nntptest.Options{Pipe: true, Latency: 100 * time.Millisecond})
			addSeg(t, s, "a@x", randData(1, 20_000))
			f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 6)}, Options{DialContext: s.Dial, KeepAlive: -1})
			p := poolFor(t, f, "p")
			openConns(t, p, 2)
			go func() { _, _, _, _ = f.PreviewArticle(t.Context(), "a@x", nil, always) }()
			synctest.Wait()
			conns := holdConns(t, p, 1)
			p.mu.Lock()
			p.limit.pause(time.Now().Add(time.Hour), true)
			p.mu.Unlock()
			started := time.Now()
			conns = append(conns, holdConns(t, p, 1)...) // the picture's, when it is back
			if took := time.Since(started); took > time.Second || s.Stats().Accepted != 2 {
				t.Errorf("it took %v, %d connections", took, s.Stats().Accepted)
			}
			for _, c := range conns {
				p.put(c, core.PriorityLive)
			}
		})
	})
}

// To plays a picture is one more reader that has a place: an account that costs helps
// just as often, if the owner allows that.
func TestPreviewArticleIsOneMoreReader(t *testing.T) {
	run := func(first string) (paid int) {
		synctest.Test(t, func(t *testing.T) {
			var servers []*nntptest.Server
			var providers []config.UsenetProvider
			for i := range 2 {
				s := nntptest.Start(t, nntptest.Options{Pipe: true, Latency: 100 * time.Millisecond})
				for _, id := range []string{"first@x", "a0@x", "a1@x", "a2@x"} {
					addSeg(t, s, id, randData(1, 20_000))
				}
				p := s.Provider(fmt.Sprint(i), 3)
				p.Priority, p.Backfill = i, i == 1
				servers, providers = append(servers, s), append(providers, p)
			}
			f := newFetcher(t, providers, Options{DialContext: nntptest.Dialer(servers...), KeepAlive: -1})
			openConns(t, poolFor(t, f, "0"), 3)
			ctx := core.WithUsenetThroughputRoute(t.Context(), core.UsenetThroughputRoute{Borrow: true, AllowBackfill: true})
			var wg sync.WaitGroup
			wg.Go(func() {
				var err error
				switch first {
				case "a picture":
					_, _, _, err = f.PreviewArticle(ctx, "first@x", nil, always)
				case "a reader":
					_, err = f.Body(ctx, "first@x", nil, core.PriorityLive)
				}
				if err != nil {
					t.Error(err)
				}
			})
			for i := range 3 {
				synctest.Wait()
				wg.Go(func() {
					if _, err := f.Body(ctx, fmt.Sprintf("a%d@x", i), nil, core.PriorityLive); err != nil {
						t.Error(err)
					}
				})
			}
			wg.Wait()
			paid = servers[1].Stats().Commands["BODY"]
		})
		return paid
	}
	if none, reader, picture := run("nobody"), run("a reader"), run("a picture"); none != 0 || reader != 1 || picture != 1 {
		t.Errorf("%d articles from the account that costs, %d beside another reader, %d beside a picture", none, reader, picture)
	}
}

// An article may take twice as long as others from the account do, between one second
// and three. A slower account is not asked, which is no error of it.
func TestPreviewArticleTakesItsTime(t *testing.T) {
	for _, tc := range []struct {
		name     string
		perSec   int64
		measured bool
		reads    bool
		sent     int
		took     time.Duration // at most
	}{
		{"fast enough", 100_000, false, true, 1, time.Second},
		{"too slow, not known yet", 60_000, false, false, 1, time.Second},
		{"slow, and known to be", 60_000, true, true, 1, 1300 * time.Millisecond},
		{"slower, and known to be", 30_000, true, true, 1, 2500 * time.Millisecond},
		{"too slow, and known to be", 20_000, true, false, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := nntptest.Start(t, nntptest.Options{Pipe: true, BytesPerSecond: tc.perSec})
				addSeg(t, s, "a@x", randData(1, 70_000))
				addSeg(t, s, "b@x", randData(1, 70_000))
				f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 10)}, Options{DialContext: s.Dial, KeepAlive: -1})
				p := poolFor(t, f, "p")
				openConns(t, p, 3)
				if tc.measured {
					if _, err := f.Body(t.Context(), "b@x", nil, core.PriorityReadahead); err != nil {
						t.Fatal(err)
					}
				}
				started := time.Now()
				_, _, cost, err := f.PreviewArticle(t.Context(), "a@x", nil, always)
				if (err == nil) != tc.reads || cost.Requests != tc.sent || time.Since(started) > tc.took {
					t.Errorf("%v, cost %+v, after %v", err, cost, time.Since(started))
				}
				if paused := tc.sent == 1 && !tc.reads; p.previewsPaused() != paused {
					t.Errorf("paused: %v", !paused)
				}
			})
		})
	}
}

// An article that was asked for behind another one on its connection waits for that one.
func TestPreviewArticleGoesByArticlesOfTheirOwn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := nntptest.Start(t, nntptest.Options{Pipe: true, BytesPerSecond: 30_000})
		for _, id := range []string{"a@test", "b@test", "picture@x"} {
			addSeg(t, s, id, randData(1, 70_000))
		}
		f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 14)}, Options{DialContext: s.Dial, KeepAlive: -1, BodyPipelineDepth: 4})
		p := poolFor(t, f, "p")
		openConns(t, p, 14)
		one := func() time.Duration { // for an article alone, in turn with two on one connection
			began := time.Now()
			if _, err := f.Body(t.Context(), "b@test", nil, core.PriorityLive); err != nil {
				t.Fatal(err)
			}
			return time.Since(began)
		}()
		for range 5 {
			pipelineTwo(t, s, p)
		}
		if p.avgFetch() < previewTimeMost {
			t.Fatalf("%v for an article alone, %v for all: the case tests nothing", one, p.avgFetch())
		}
		if got := p.articleTime(); got < one*9/10 || got > one*11/10 {
			t.Errorf("an article takes %v, want %v", got, one)
		}
		if _, _, _, err := f.PreviewArticle(t.Context(), "picture@x", nil, always); err != nil {
			t.Error(err)
		}
	})
}

// A login that failed is left alone on its other port too.
func TestPreviewArticlePausesALogin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := nntptest.Start(t, nntptest.Options{Pipe: true})
		addSeg(t, s, "a@x", randData(1, 20_000))
		one, two := s.Provider("one", 6), s.Provider("two", 6)
		two.Port++
		two.Priority = 1
		dial := func(ctx context.Context, network, _ string) (net.Conn, error) {
			return s.Dial(ctx, network, s.Addr())
		}
		f := newFetcher(t, []config.UsenetProvider{one, two}, Options{DialContext: dial, KeepAlive: -1})
		openConns(t, poolFor(t, f, "one"), 3)
		openConns(t, poolFor(t, f, "two"), 3)
		s.SetFault(func(cmd, _ string) nntptest.Fault { return nntptest.Fault{Drop: cmd == "BODY"} })
		for i := range 2 {
			if _, _, cost, err := f.PreviewArticle(t.Context(), "a@x", nil, always); err == nil || cost.Requests != 1-i {
				t.Errorf("try %d: cost %+v, %v", i+1, cost, err)
			}
		}
		// What is over is forgotten.
		a := &f.sockets.previews
		a.after[providerAccount{host: "gone"}] = time.Now().Add(time.Minute)
		a.after[providerAccount{host: "other"}] = time.Now().Add(time.Hour)
		time.Sleep(time.Minute)
		poolFor(t, f, "one").pausePreviews()
		if len(a.after) != 2 {
			t.Errorf("%d pauses, want two", len(a.after))
		}
	})
}

// Nothing goes on after the end.
func TestPreviewArticleEndsWithTheFetcher(t *testing.T) {
	for _, removed := range []bool{false, true} {
		t.Run(fmt.Sprintf("removed before %v", removed), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := nntptest.Start(t, nntptest.Options{Pipe: true})
				addSeg(t, s, "hang@x", randData(1, 20_000))
				hangingBodies(s, "hang")
				f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 10)}, Options{DialContext: s.Dial, KeepAlive: -1})
				p := poolFor(t, f, "p")
				openConns(t, p, 3)
				got := make(chan error, 1)
				go func() {
					_, _, _, err := f.PreviewArticle(t.Context(), "hang@x", nil, always)
					got <- err
				}()
				synctest.Wait()
				started := time.Now()
				if removed {
					f.Update(nil)
					f.Update(nil) // forgets the removed ones that are done
				}
				f.Close()
				p.mu.Lock()
				live := p.live
				p.mu.Unlock()
				if took := time.Since(started); took != 0 || live != 0 {
					t.Errorf("closed after %v with %d connections", took, live)
				}
				if err := <-got; !errors.Is(err, core.ErrNotAvailable) || p.previewsPaused() {
					t.Errorf("%v, paused %v", err, p.previewsPaused())
				}
			})
		})
	}
}

// Some accounts are left alone altogether.
func TestPreviewArticleStaysAway(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Fetcher, *pool)
		reads  bool
	}{
		{"nothing speaks against it", func(*Fetcher, *pool) {}, true},
		{"other servers use the account too", func(f *Fetcher, _ *pool) { f.SetConnectionShare(func(n int) int { return n }) }, false},
		{"it was silent lately", func(_ *Fetcher, p *pool) {
			p.brk.mu.Lock()
			p.brk.silentUntil = p.brk.now().Add(time.Minute)
			p.brk.mu.Unlock()
		}, false},
		{"it asked us to wait", func(_ *Fetcher, p *pool) { p.brk.pauseAccount("p", time.Minute) }, false},
		{"a play's article is queued", func(_ *Fetcher, p *pool) {
			p.bodyMu.Lock()
			p.bodyQueue[core.PriorityLive] = append(p.bodyQueue[core.PriorityLive], nil)
			p.bodyMu.Unlock()
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := nntptest.Start(t, nntptest.Options{Pipe: true})
				addSeg(t, s, "a@x", randData(1, 20_000))
				f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 10)}, Options{DialContext: s.Dial, KeepAlive: -1})
				p := poolFor(t, f, "p")
				openConns(t, p, 4)
				tc.change(f, p)
				if _, _, cost, err := f.PreviewArticle(t.Context(), "a@x", nil, always); (err == nil) != tc.reads || cost.Requests > 0 != tc.reads {
					t.Errorf("cost %+v, err %v", cost, err)
				}
				p.bodyMu.Lock()
				clear(p.bodyQueue[core.PriorityLive])
				p.bodyQueue[core.PriorityLive] = nil
				p.bodyMu.Unlock()
			})
		})
	}
	t.Run("it is removed in the middle", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := nntptest.Start(t, nntptest.Options{Pipe: true, Latency: 100 * time.Millisecond})
			addSeg(t, s, "a@x", randData(1, 20_000))
			f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 10)}, Options{DialContext: s.Dial, KeepAlive: -1})
			openConns(t, poolFor(t, f, "p"), 4)
			go func() { _, _, _, _ = f.PreviewArticle(t.Context(), "a@x", nil, always) }()
			synctest.Wait()
			f.Update(nil)
			time.Sleep(time.Minute)
			if n := s.Stats().Active; n != 0 {
				t.Errorf("%d connections are still open", n)
			}
		})
	})
}

// One article is asked for once, of one account, and none beside it.
func TestPreviewArticleIsOneRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		one := nntptest.Start(t, nntptest.Options{Pipe: true, Latency: 100 * time.Millisecond})
		two := nntptest.Start(t, nntptest.Options{Pipe: true, Latency: 100 * time.Millisecond})
		addSeg(t, one, "a@x", randData(1, 20_000))
		addSeg(t, two, "a@x", randData(1, 20_000))
		addSeg(t, two, "b@x", randData(1, 20_000))
		second := two.Provider("second", 10)
		second.Priority = 1
		f := newFetcher(t, []config.UsenetProvider{one.Provider("first", 10), second}, Options{DialContext: nntptest.Dialer(one, two), KeepAlive: -1})
		openConns(t, poolFor(t, f, "first"), 4)
		openConns(t, poolFor(t, f, "second"), 4)
		if _, _, cost, err := f.PreviewArticle(t.Context(), "b@x", nil, always); !errors.Is(err, core.ErrArticleMissing) || cost.Requests != 1 {
			t.Errorf("missing at the first account: %+v, %v", cost, err)
		}
		go func() { _, _, _, _ = f.PreviewArticle(t.Context(), "a@x", nil, always) }()
		synctest.Wait()
		if _, _, cost, err := f.PreviewArticle(t.Context(), "b@x", nil, always); !errors.Is(err, core.ErrNotAvailable) || cost.Requests != 0 {
			t.Errorf("beside another one: %+v, %v", cost, err)
		}
		time.Sleep(time.Second)
		if n, m := one.Stats().Commands["BODY"], articleCommands(two); n != 2 || m != 0 {
			t.Errorf("%d and %d commands", n, m)
		}
	})
}

// A connection that a play gave back in the meantime stays the first to be used again.
func TestPreviewArticleGoesBackBelowNewerOnes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := nntptest.Start(t, nntptest.Options{Pipe: true, Latency: 100 * time.Millisecond})
		addSeg(t, s, "a@x", randData(1, 20_000))
		f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 10)}, Options{DialContext: s.Dial, KeepAlive: -1})
		p := poolFor(t, f, "p")
		openConns(t, p, 3)
		time.Sleep(time.Second)
		var wg sync.WaitGroup
		wg.Go(func() {
			if _, _, _, err := f.PreviewArticle(t.Context(), "a@x", nil, always); err != nil {
				t.Error(err)
			}
		})
		time.Sleep(10 * time.Millisecond)
		openConns(t, p, 1)
		wg.Wait()
		p.mu.Lock()
		defer p.mu.Unlock()
		if n := len(p.idle); n != 3 || !p.idle[2].idleSince.After(p.idle[1].idleSince) || !p.idle[1].idleSince.Equal(p.idle[0].idleSince) {
			t.Errorf("%d idle, not in the order of their use", n)
		}
	})
}

// refusePlay has the server refuse a play one more than the n connections that it
// allows, of which idle ones are left afterwards.
func refusePlay(t *testing.T, s *nntptest.Server, p *pool, n, idle int) {
	t.Helper()
	s.SetMaxConns(n)
	conns := holdConns(t, p, n)
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := p.get(ctx, core.PriorityLive); err == nil {
		t.Fatal("not refused")
	}
	for i, c := range conns {
		if i >= idle {
			c.Close()
		}
		p.put(c, core.PriorityLive)
	}
}

// A connection that the server has closed is neither used nor counted as the one
// that is left, and nobody is blamed for it.
func TestPreviewArticleNeedsConnectionsThatStillStand(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	addSeg(t, s, "a@x", randData(1, 20_000))
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 10)}, Options{KeepAlive: -1})
	p := poolFor(t, f, "p")
	openConns(t, p, 1)
	p.mu.Lock()
	old := p.idle[0]
	p.mu.Unlock()
	s.DropConnections()
	for !old.idlePeerClosed() {
		time.Sleep(time.Millisecond)
	}
	c, err := p.dialNew(t.Context(), 0)
	if err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	c.idleSince = time.Now()
	p.idle = append(p.idle, c)
	p.mu.Unlock()
	for _, closed := range []string{"older", "newer"} {
		if _, _, cost, err := f.PreviewArticle(t.Context(), "a@x", nil, always); core.SourceRetryAt(err).IsZero() || cost.Requests != 0 || p.previewsPaused() {
			t.Errorf("the %s is closed: cost %+v, err %v, paused %v", closed, cost, err, p.previewsPaused())
		}
		p.mu.Lock()
		slices.Reverse(p.idle)
		p.mu.Unlock()
	}
}

// Connections that only previews use are closed as soon as without them.
func TestPreviewArticleKeepsNoConnectionOpen(t *testing.T) {
	run := func(pictures bool) (open []int, read int) {
		synctest.Test(t, func(t *testing.T) {
			s := nntptest.Start(t, nntptest.Options{Pipe: true})
			addSeg(t, s, "a@x", randData(1, 20_000))
			f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 10)}, Options{DialContext: s.Dial, KeepAlive: -1})
			p := poolFor(t, f, "p")
			openConns(t, p, 6)
			for range 40 {
				time.Sleep(5 * time.Second)
				if pictures {
					if _, _, _, err := f.PreviewArticle(t.Context(), "a@x", nil, always); err == nil {
						read++
					}
				}
				synctest.Wait()
				open = append(open, statsFor(f, "p").LiveConnections)
			}
		})
		return open, read
	}
	without, _ := run(false)
	with, read := run(true)
	if !slices.Equal(with, without) || with[len(with)-1] != 0 || read < 10 {
		t.Errorf("%d pictures: open %v, without any %v", read, with, without)
	}
}

// A play that wants every connection while a picture is being read waits at most for
// about the time of one article, whether that one ends or hangs. The same goes for one
// that comes later, while the server still counts the connection of one that hung. Nothing else follows from it.
func TestPreviewArticleCostsAPlayOneArticle(t *testing.T) {
	const size = 6
	run := func(t *testing.T, teardown time.Duration, picture string, before time.Duration) (took time.Duration) {
		synctest.Test(t, func(t *testing.T) {
			s := nntptest.Start(t, nntptest.Options{Pipe: true, MaxConns: size, TeardownDelay: teardown, Latency: 60 * time.Millisecond, BytesPerSecond: 500_000})
			second := nntptest.Start(t, nntptest.Options{Pipe: true})
			for _, id := range []string{"good@x", "hang@x"} {
				addSeg(t, s, id, randData(1, 70_000))
			}
			for i := range size {
				addSeg(t, s, fmt.Sprintf("a%d@x", i), randData(int64(i), 70_000))
				addSeg(t, second, fmt.Sprintf("a%d@x", i), randData(int64(i), 70_000))
			}
			hangingBodies(s, "hang")
			other := second.Provider("second", size)
			other.Priority, other.Backfill = 1, true // each article costs
			f := newFetcher(t, []config.UsenetProvider{s.Provider("p", size), other}, Options{DialContext: nntptest.Dialer(s, second), KeepAlive: -1})
			p := poolFor(t, f, "p")
			openConns(t, p, size)
			var wg sync.WaitGroup
			if picture != "" {
				wg.Go(func() {
					if _, _, cost, _ := f.PreviewArticle(t.Context(), picture, nil, always); cost.Requests != 1 {
						t.Error("no picture was read")
					}
				})
				synctest.Wait()
			}
			time.Sleep(before)
			started := time.Now()
			for i := range size {
				wg.Go(func() {
					if _, err := f.Body(t.Context(), fmt.Sprintf("a%d@x", i), nil, core.PriorityLive); err != nil {
						t.Error(err)
					}
					d := time.Since(started)
					p.mu.Lock()
					took = max(took, d)
					p.mu.Unlock()
				})
			}
			wg.Wait()
			if st := statsFor(f, "p"); st.State != StateOK || st.LimitLearned || st.LimitRefusals != 0 || st.Errors != 0 || p.brk.allow() != nil {
				t.Errorf("stats %+v", st)
			}
			if n := articleCommands(second); n != 0 {
				t.Errorf("before %v: the account that costs got %d commands, all took %v", before, n, took)
			}
		})
		return took
	}
	one := run(t, 0, "", 0)
	for _, teardown := range []time.Duration{0, time.Second, 3 * time.Second} {
		for _, picture := range []string{"good@x", "hang@x"} {
			t.Run(fmt.Sprintf("%s/teardown %v", picture, teardown), func(t *testing.T) {
				var most time.Duration
				for before := time.Duration(0); before <= previewTimeLeast+teardown; before += 100 * time.Millisecond {
					most = max(most, run(t, teardown, picture, before))
				}
				t.Logf("%v without a picture, at most %v with one", one, most)
				if most > 2*one+one/5 {
					t.Errorf("it took %v, without a picture %v", most, one)
				}
			})
		}
	}
	// With everything else held, the picture's place is back after its second.
	t.Run("the rest is busy", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := nntptest.Start(t, nntptest.Options{Pipe: true})
			addSeg(t, s, "hang@x", randData(1, 70_000))
			hangingBodies(s, "hang")
			f := newFetcher(t, []config.UsenetProvider{s.Provider("p", size)}, Options{DialContext: s.Dial, KeepAlive: -1})
			p := poolFor(t, f, "p")
			openConns(t, p, size)
			go func() { _, _, _, _ = f.PreviewArticle(t.Context(), "hang@x", nil, always) }()
			synctest.Wait()
			started := time.Now()
			conns := holdConns(t, p, size)
			if took := time.Since(started); took > previewTimeLeast {
				t.Errorf("it took %v", took)
			}
			for _, c := range conns {
				p.put(c, core.PriorityLive)
			}
		})
	})
}

// The settings may change after an account was chosen and before its article is asked
// for, where nothing is under way yet that could be ended.
func TestPreviewArticleAsksAgainBeforeTheCommand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := nntptest.Start(t, nntptest.Options{Pipe: true})
		addSeg(t, s, "a@x", randData(1, 5000))
		p := s.Provider("p", 6)
		f := newFetcher(t, []config.UsenetProvider{p}, Options{DialContext: s.Dial, UseGroup: true, KeepAlive: -1})
		openConns(t, poolFor(t, f, "p"), 2)
		pools, _ := f.previewPools("<a@x>")
		if len(pools) != 1 {
			t.Fatalf("%d accounts", len(pools))
		}
		p.Metered = true
		f.Update([]config.UsenetProvider{p}) // keeps the pool: it is the only account
		c := pools[0].borrowForPreview()
		if c == nil {
			t.Fatal("no place: the case is not tested")
		}
		var cost core.PreviewCost
		_, err := f.readPreview(t.Context(), pools[0], c, "<a@x>", []string{"g"}, always, &cost)
		if n := articleCommands(s); err == nil || n != 0 || cost != (core.PreviewCost{}) {
			t.Errorf("%d commands, cost %+v, err %v", n, cost, err)
		}
		// The caller has the last word, also after the group was chosen.
		p.Metered = false
		f.Update([]config.UsenetProvider{p})
		for _, last := range []int{1, 2} {
			asked := 0
			_, _, cost, err := f.PreviewArticle(t.Context(), "a@x", []string{fmt.Sprint("g", last)}, func() error {
				if asked++; asked == last {
					return core.PreviewLoading(time.Now())
				}
				return nil
			})
			if n := s.Stats().Commands["BODY"]; n != 0 || cost.Requests != 0 || core.SourceRetryAt(err).IsZero() || pools[0].previewsPaused() {
				t.Errorf("no after %d: %d commands, cost %+v, err %v", last, n, cost, err)
			}
		}
		if st := statsFor(f, "p"); st.IdleConnections != 2 {
			t.Errorf("%d idle connections, want 2", st.IdleConnections)
		}
	})
}

// learned is what a pool goes by after errors and refusals.
type learned struct {
	state         string
	allowed       bool
	size, cap     int
	ceiling       int
	dialFails     int
	asking        int
	dialAfter     time.Time
	fails, errs   int64
	refusals      int64
	misses        int64
	first, latest ewma
}

func learnedBy(p *pool) learned {
	st := p.stats()
	p.mu.Lock()
	defer p.mu.Unlock()
	l := &p.limit
	return learned{state: st.State, allowed: p.brk.allow() == nil, size: st.MaxConnections, cap: l.cap, ceiling: l.ceiling,
		dialFails: l.dialFails, asking: l.asking, dialAfter: l.dialAfter, fails: int64(p.brk.connectFailCount()), errs: st.Errors,
		refusals: st.LimitRefusals + st.TeardownRefusals, misses: st.Misses + st.BodyMisses, first: p.firstByte, latest: p.fetching}
}

// An error, a refusal and a missing article stay with the picture. Previews then
// leave the provider alone for five minutes.
func TestPreviewArticleTeachesNothing(t *testing.T) {
	refuse := func(cmd string, code int, text string) func(*testing.T, *nntptest.Server, *pool) {
		return func(t *testing.T, s *nntptest.Server, p *pool) {
			s.SetFault(func(c, _ string) nntptest.Fault {
				if c != cmd {
					return nntptest.Fault{}
				}
				return nntptest.Fault{Code: code, Text: text}
			})
		}
	}
	for _, tc := range []struct {
		name   string
		before func(*testing.T, *nntptest.Server, *pool)
		pauses bool
	}{
		{"missing", refuse("BODY", 430, "no such article"), false},
		{"taken down", refuse("BODY", 451, "removed"), false},
		{"too many connections at the BODY", refuse("BODY", 502, "too many connections"), true},
		{"asked too often", refuse("BODY", 429, "slow down"), true},
		{"closing", refuse("BODY", 400, "going away"), true},
		{"login needed", refuse("BODY", 480, "authentication required"), true},
		{"dropped", func(_ *testing.T, s *nntptest.Server, _ *pool) {
			s.SetFault(func(c, _ string) nntptest.Fault { return nntptest.Fault{Drop: c == "BODY"} })
		}, true},
		{"silent", func(_ *testing.T, s *nntptest.Server, _ *pool) {
			s.SetFault(func(c, _ string) nntptest.Fault {
				if c == "BODY" {
					return nntptest.Fault{Delay: time.Hour}
				}
				return nntptest.Fault{}
			})
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := nntptest.Start(t, nntptest.Options{Pipe: true})
				addSeg(t, s, "a@x", randData(1, 20_000))
				f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 6)}, Options{DialContext: s.Dial, KeepAlive: -1})
				p := poolFor(t, f, "p")
				openConns(t, p, 3)
				tc.before(t, s, p)
				before := learnedBy(p)
				if _, _, _, err := f.PreviewArticle(t.Context(), "a@x", nil, always); err == nil {
					t.Fatal("it was read")
				}
				if after := learnedBy(p); after != before {
					t.Errorf("before %+v\nafter  %+v", before, after)
				}
				if f.misses.get("<a@x>") != nil {
					t.Error("the miss is remembered")
				}
				s.SetFault(nil)
				if _, err := f.Body(t.Context(), "a@x", nil, core.PriorityLive); err != nil {
					t.Errorf("a play afterwards: %v", err)
				}
				ask := func() bool {
					_, _, cost, _ := f.PreviewArticle(t.Context(), "a@x", nil, always)
					return cost.Requests > 0
				}
				if ask() == tc.pauses {
					t.Errorf("the next one is asked for: %v", !tc.pauses)
				}
				if tc.pauses {
					time.Sleep(previewPause - time.Second)
					if ask() {
						t.Error("asked again too early")
					}
					time.Sleep(2 * time.Second)
					openConns(t, p, 2)
					if !ask() {
						t.Error("not asked again after the pause")
					}
				}
			})
		})
	}
}

// The article is checked and charged like any other one, and a play that comes
// to it later gets it for itself.
func TestPreviewArticleChecksAndCharges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := nntptest.Start(t, nntptest.Options{Pipe: true})
		want := randData(1, 700_000)
		addSeg(t, s, "a@x", want)
		addSeg(t, s, "bad@x", want)
		if err := s.Corrupt("bad@x"); err != nil {
			t.Fatal(err)
		}
		f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 6)}, Options{DialContext: s.Dial, KeepAlive: -1, UseGroup: true})
		p := poolFor(t, f, "p")
		openConns(t, p, 3)
		var charged, most int64
		left := int64(1 << 40)
		ctx := core.WithQuotaBudget(t.Context(), func(_ context.Context, kind, source string, n int64) error {
			if kind != "bytes" || source != "usenet" {
				t.Errorf("charged as %s of %s", kind, source)
			}
			if n > left {
				return core.ErrBudgetExhausted
			}
			most = max(most, n)
			charged, left = charged+n, left-n
			return nil
		})
		data, article, cost, err := f.PreviewArticle(ctx, "a@x", nil, always)
		if err != nil || !bytes.Equal(data, want) || article.End != int64(len(want)) || !article.CRCChecked {
			t.Fatalf("%d bytes, %+v, %v", len(data), article, err)
		}
		if cost.Requests != 1 || cost.Received != charged || charged < int64(len(want)) || most > 256<<10 {
			t.Errorf("cost %+v, charged %d, at most %d at once", cost, charged, most)
		}
		if _, _, _, err := f.PreviewArticle(ctx, "bad@x", nil, always); !errors.Is(err, core.ErrArticleCorrupt) {
			t.Errorf("a damaged article: %v", err)
		}
		other := core.WithArticlePartValidator(ctx, func([]byte, core.ArticlePart) error { return errors.New("another part") })
		if _, _, _, err := f.PreviewArticle(other, "a@x", nil, always); !errors.Is(err, core.ErrArticleCorrupt) {
			t.Errorf("the wrong part: %v", err)
		}
		if n := s.Stats().Accepted; n != 3 {
			t.Errorf("%d connections, the three were still good", n)
		}
		body := s.Stats().Commands["BODY"]
		left = 0
		if _, _, cost, err := f.PreviewArticle(ctx, "a@x", nil, always); !errors.Is(err, core.ErrBudgetExhausted) || cost != (core.PreviewCost{}) || s.Stats().Commands["BODY"] != body {
			t.Errorf("without an allowance: %+v, %v", cost, err)
		}
		if _, _, _, err := f.PreviewArticle(ctx, "a@x", []string{"g"}, always); !errors.Is(err, core.ErrBudgetExhausted) || s.Stats().Commands["GROUP"] != 0 {
			t.Errorf("a group was chosen without an allowance: %v", err)
		}
		left = 300 << 10
		if _, _, cost, err := f.PreviewArticle(ctx, "a@x", nil, always); !errors.Is(err, core.ErrBudgetExhausted) || cost.Received > 256<<10 {
			t.Errorf("with a part of it: %+v, %v", cost, err)
		}
		if p.previewsPaused() || p.brk.allow() != nil {
			t.Error("the provider is blamed")
		}

		// Somebody is loading it.
		left = 1 << 40
		openConns(t, p, 4)
		s.SetLatency(time.Second)
		var wg sync.WaitGroup
		wg.Go(func() {
			if _, err := f.Body(t.Context(), "a@x", nil, core.PriorityReadahead); err != nil {
				t.Error(err)
			}
		})
		synctest.Wait()
		if _, _, cost, err := f.PreviewArticle(ctx, "a@x", nil, always); core.SourceRetryAt(err).IsZero() || cost.Requests != 0 {
			t.Errorf("while it is loading: %+v, %v", cost, err)
		}
		wg.Wait()
		// And the other way round a play reads it itself.
		left = 1 << 40
		s.SetLatency(100 * time.Millisecond)
		wg.Go(func() { _, _, _, _ = f.PreviewArticle(ctx, "a@x", nil, always) })
		synctest.Wait()
		body = s.Stats().Commands["BODY"]
		if _, err := f.Body(t.Context(), "a@x", nil, core.PriorityLive); err != nil {
			t.Error(err)
		}
		wg.Wait()
		if s.Stats().Commands["BODY"] == body {
			t.Error("the play was given the picture's article")
		}
	})
}

// A play that is well leaves nearly every picture its articles. What it loads follows
// the defaults of internal/stream: a read-ahead of eight articles that starts one for
// each that was watched, 8 MiB at a time for the disk with four articles at once, and
// every half minute sixteen at once, as after a jump. All sizes are a tenth of the real
// ones, and so are the speeds.
func TestPreviewArticleFitsBesideAPlay(t *testing.T) {
	const (
		article  = 70_000 // stands for 700 KB
		watching = 5 * time.Minute
		wanted   = 3 // articles for a picture
	)
	for _, tc := range []struct{ size, film, perSec int }{
		{8, 125_000, 190_000}, {10, 750_000, 190_000}, {20, 750_000, 190_000}, {50, 750_000, 190_000}, {10, 750_000, 500_000},
	} {
		t.Run(fmt.Sprintf("%d connections of %d KB/s, film %d KB/s", tc.size, tc.perSec/100, tc.film/100), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := nntptest.Start(t, nntptest.Options{Pipe: true, MaxConns: tc.size, Latency: 60 * time.Millisecond, BytesPerSecond: int64(tc.perSec)})
				const ids = 100
				for i := range ids {
					for _, kind := range []string{"near", "disk", "jump"} {
						addSeg(t, s, fmt.Sprintf("%s%d@x", kind, i), randData(int64(i), article))
					}
				}
				addSeg(t, s, "picture@x", randData(1, article))
				f := New([]config.UsenetProvider{s.Provider("p", tc.size)}, Options{DialContext: s.Dial, Logger: quiet})
				defer f.Close()
				ctx, cancel := context.WithCancel(t.Context())
				var wg sync.WaitGroup
				read := func(id string, prio core.Priority) {
					wctx := ctx
					if prio == core.PriorityPrefetch {
						wctx = core.WithUsenetCacheFill(core.WithInterruptiblePrefetch(ctx))
					}
					if _, err := f.Body(wctx, id, nil, prio); err != nil && ctx.Err() == nil && prio != core.PriorityPrefetch {
						t.Errorf("%s: %v", id, err)
					}
				}
				each := article * time.Second / time.Duration(tc.film)
				near := make(chan string, 8)
				for range 8 {
					wg.Go(func() {
						for id := range near {
							read(id, core.PriorityReadahead)
						}
					})
				}
				wg.Go(func() {
					defer close(near)
					for i := 0; ctx.Err() == nil; i++ {
						near <- fmt.Sprintf("near%d@x", i%ids)
						if i >= 8 {
							time.Sleep(each)
						}
					}
				})
				wg.Go(func() {
					for i := 0; ctx.Err() == nil; {
						var batch sync.WaitGroup
						next := make(chan string, 12)
						for range 12 {
							next <- fmt.Sprintf("disk%d@x", i%ids)
							i++
						}
						close(next)
						began := time.Now()
						for range 4 {
							batch.Go(func() {
								for id := range next {
									read(id, core.PriorityPrefetch)
								}
							})
						}
						batch.Wait()
						time.Sleep(max(0, 12*each-time.Since(began)))
					}
				})
				wg.Go(func() {
					for i := 0; ctx.Err() == nil; {
						time.Sleep(30 * time.Second)
						var jump sync.WaitGroup
						for range 16 {
							id := fmt.Sprintf("jump%d@x", i%ids)
							i++
							jump.Go(func() { read(id, core.PriorityLive) })
						}
						jump.Wait()
					}
				})
				time.Sleep(time.Minute)
				got, tries := 0, 0
				for begin := time.Now(); time.Since(begin) < watching; tries++ {
					sent := false
					for range wanted {
						_, _, cost, err := f.PreviewArticle(ctx, "picture@x", nil, always)
						sent = sent || cost.Requests > 0
						if err != nil {
							break
						}
						got++
					}
					if sent {
						time.Sleep(5 * time.Second)
					} else {
						time.Sleep(time.Second)
					}
				}
				cancel()
				wg.Wait()
				t.Logf("%d articles in %d tries", got, tries)
				// Half of a film of two hours after the first 13 minutes.
				if need := 60 * wanted * int(watching/time.Minute) / 13; got < need {
					t.Errorf("%d articles, want %d", got, need)
				}
			})
		})
	}
}
