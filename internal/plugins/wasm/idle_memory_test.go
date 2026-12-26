package wasm

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// A plugin's instance keeps the memory of its largest answer, and a pool the
// instances of its busiest moment. Both go back after a while, a ready
// instance stays for the next call, and one in use is never touched.
func TestIdleJSInstancesGiveMemoryBack(t *testing.T) {
	p, err := testEngine(t).LoadJS("test.idle", "1", `
let calls = 0;
globalThis.handle = function(req) {
  calls++;
  if (req.path === "/big") {
    const held = [];
    for (let i = 0; i < 160; i++) held.push("x".repeat(256 * 1024) + i);
    return { status: 200, body: String(held.length) };
  }
  return { status: 200, body: "ok" };
};`, nil, Limits{Deadline: 30 * time.Second, PoolSize: 3})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	start := time.Now()
	var passed atomic.Int64
	p.svc.mu.Lock()
	p.svc.clock = func() time.Time { return start.Add(time.Duration(passed.Load())) }
	p.svc.mu.Unlock()
	call := func(path string) {
		t.Helper()
		if resp, err := p.Call(t.Context(), Request{Method: "GET", Path: path}); err != nil || resp.Status != 200 {
			t.Fatalf("%s: %+v, %v", path, resp, err)
		}
	}
	memory := func() (idle int, bytes uint32) {
		p.svc.mu.Lock()
		defer p.svc.mu.Unlock()
		for _, in := range p.svc.idle {
			bytes += in.(*jsInstance).rt.Mem().Size()
		}
		return len(p.svc.idle), bytes
	}
	lend := func(n int) (lent []instance) {
		t.Helper()
		for range n {
			in, err := p.svc.get(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			lent = append(lent, in)
		}
		return lent
	}
	call("/ok")
	_, small := memory()
	for _, in := range lend(3) {
		p.svc.put(in, true)
	}
	call("/big")
	idle, grown := memory()
	if idle != 3 || grown < 3*small+grownBytes {
		t.Fatalf("busy: %d idle instances with %d MiB, one starts with %d MiB", idle, grown>>20, small>>20)
	}

	// The plugin goes on answering small calls while nothing grows.
	passed.Store(int64(poolIdleAge / 2))
	call("/ok")
	p.svc.trim()
	if n, bytes := memory(); n != 3 || bytes != grown {
		t.Fatalf("before the age: %d idle instances with %d MiB", n, bytes>>20)
	}
	passed.Store(int64(poolIdleAge))
	call("/ok")

	// One in use stays as it is.
	busy := lend(1)
	p.svc.trim()
	if in := busy[0].(*jsInstance); in.peak < in.built+grownBytes {
		t.Fatal("the lent instance is not the grown one")
	}
	p.svc.put(busy[0], true)
	call("/ok")

	p.svc.trim()
	n, bytes := memory()
	if n != 1 || bytes > small+small/2 {
		t.Fatalf("%d idle instances with %d MiB stay, one starts with %d MiB", n, bytes>>20, small>>20)
	}
	if stats := p.svc.snapshot(); stats.InUse != 0 || p.svc.live != 1 {
		t.Fatalf("pool counts %d in use and %d live", stats.InUse, p.svc.live)
	}
	began := time.Now()
	call("/ok")
	first := time.Since(began)
	began = time.Now()
	lent := lend(3) // the pool grows back when it is needed
	t.Logf("memory %d to %d KiB, first call after it %s, building two more %s", grown>>10, bytes>>10, first, time.Since(began))
	for _, in := range lent {
		p.svc.put(in, true)
	}
	if n, _ := memory(); n != 3 {
		t.Fatalf("%d of 3 instances after new load", n)
	}

	// Nobody calls the plugin at all: one ready instance stays.
	for range 3 {
		passed.Add(int64(2 * poolIdleAge))
		p.svc.trim()
		if n, _ := memory(); n != 1 {
			t.Fatalf("%d instances stay for the next call, want 1", n)
		}
	}
	call("/ok")
}

type callContextKey struct{}

// The host sends a plugin its settings once, to one instance. A plugin may
// keep them in a variable, so whatever takes that instance's place has to
// know them, over the network route the owner chose for the plugin.
func TestReplacedJSInstanceKeepsItsSettings(t *testing.T) {
	const source = `
let token = "none";
globalThis.handle = function(req) {
  if (req.path === "/ether/configure") {
    const settings = req.body || {};
    if (settings.token === "refused") return { status: 200, body: { fieldErrors: { token: "no" } } };
    ether.http.fetch({ url: "https://example.test/login" });
    token = settings.token;
    return { status: 200, body: {} };
  }
  if (req.path === "/big") {
    const held = [];
    for (let i = 0; i < 160; i++) held.push("x".repeat(256 * 1024) + i);
  }
  return { status: 200, body: token };
};`
	for _, tc := range []struct {
		name     string
		stored   string // what the settings hold when the instance is replaced
		edit     bool   // the owner saves while the replacement is built
		replaced bool
		answer   string
	}{
		{name: "replaced", stored: "secret", replaced: true, answer: "secret"},
		{name: "refused by the plugin", stored: "refused", answer: "secret"},
		{name: "edited meanwhile", stored: "secret", edit: true, answer: "secret"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var routeless atomic.Int32
			host := HostFunc(func(ctx context.Context, name string, _ json.RawMessage) (json.RawMessage, error) {
				if name == "http.fetch" && ctx.Value(callContextKey{}) != "route" {
					routeless.Add(1)
				}
				return json.RawMessage(`{"status":200}`), nil
			})
			p, err := testEngine(t).LoadJS("test.settings", "1", source, host, Limits{Deadline: 30 * time.Second, PoolSize: 2})
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()
			route := func(ctx context.Context) context.Context {
				return context.WithValue(ctx, callContextKey{}, "route")
			}
			configure := func(token string) Request {
				return Request{Method: "POST", Path: "/ether/configure", Body: json.RawMessage(`{"token":"` + token + `"}`)}
			}
			p.SetCallContext(route)
			p.SetKeepSettings(func(context.Context, bool) (Request, error) {
				if tc.edit {
					p.SettingsCommitted()
				}
				return configure(tc.stored), nil
			}, func(resp Response) error {
				if strings.Contains(string(resp.Body), "fieldErrors") {
					return errors.New("refused")
				}
				return nil
			})
			start := time.Now()
			var passed atomic.Int64
			p.svc.mu.Lock()
			p.svc.clock = func() time.Time { return start.Add(time.Duration(passed.Load())) }
			p.svc.mu.Unlock()
			ask := func(path string) string {
				t.Helper()
				resp, err := p.Call(t.Context(), Request{Method: "GET", Path: path})
				if err != nil {
					t.Fatal(err)
				}
				return strings.Trim(string(resp.Body), `"`)
			}
			if _, err := p.Call(route(t.Context()), configure("secret")); err != nil {
				t.Fatal(err)
			}
			ask("/big")
			p.svc.mu.Lock()
			grown := p.svc.settled
			p.svc.mu.Unlock()
			if grown == nil {
				t.Fatal("no instance is known to have the settings")
			}

			// The instance grew long ago, but a settings call was recent: an
			// edit may not be stored yet, so nothing is replaced.
			passed.Store(int64(poolIdleAge / 2))
			if _, err := p.Call(route(t.Context()), configure("secret")); err != nil {
				t.Fatal(err)
			}
			// A second instance never saw the settings and was used last.
			first, _ := p.svc.get(t.Context())
			second, err := p.svc.get(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			p.svc.put(first, true)
			p.svc.put(second, true)
			passed.Store(int64(poolIdleAge))
			p.svc.trim()
			p.svc.mu.Lock()
			early := p.svc.settled
			p.svc.mu.Unlock()
			if early != grown {
				t.Fatal("replaced right after a settings call")
			}

			passed.Store(int64(poolIdleAge + replaceRest))
			p.svc.trim()
			p.svc.mu.Lock()
			left, settled := slices.Clone(p.svc.idle), p.svc.settled
			p.svc.mu.Unlock()
			if len(left) != 1 || left[0] != settled {
				t.Fatalf("%d idle instances stay, want the one with the settings", len(left))
			}
			if replaced := settled != grown; replaced != tc.replaced {
				t.Fatalf("replaced = %v, want %v", replaced, tc.replaced)
			}
			if got := ask("/setting"); got != tc.answer {
				t.Fatalf("the plugin answers with setting %q, want %q", got, tc.answer)
			}
			if n := routeless.Load(); n != 0 {
				t.Fatalf("%d calls went out without the owner's network route", n)
			}
		})
	}
}

// A replacement signs in at somebody else's server, which locks accounts that do so all
// day long. With the sign-in at the start there are at most four in 24 hours, for a
// plugin that grows at every refresh, too. A service that refuses is asked once.
func TestReplacedInstancesSignInRarely(t *testing.T) {
	const source = `
globalThis.handle = function(req) {
  if (req.path === "/ether/configure") {
    const r = ether.http.fetch({ url: "https://example.test/login" });
    return { status: 200, body: r.status === 200 ? {} : { fieldErrors: { token: "no" } } };
  }
  const held = [];
  for (let i = 0; i < 80; i++) held.push("x".repeat(256 * 1024) + i);
  return { status: 200, body: "ok" };
};`
	configure := Request{Method: "POST", Path: configurePath, Body: json.RawMessage(`{"token":"secret"}`)}
	run := func(t *testing.T, fetch func(context.Context) (json.RawMessage, error), use func(*Plugin)) {
		host := HostFunc(func(ctx context.Context, name string, _ json.RawMessage) (json.RawMessage, error) {
			if name != "http.fetch" {
				return json.RawMessage(`{}`), nil
			}
			return fetch(ctx)
		})
		p, err := testEngine(t).LoadJS("test.rarely", "1", source, host, Limits{Deadline: 30 * time.Second, PoolSize: 1})
		if err != nil {
			t.Fatal(err)
		}
		defer p.Close()
		p.SetKeepSettings(func(context.Context, bool) (Request, error) { return configure, nil }, func(resp Response) error {
			if strings.Contains(string(resp.Body), "fieldErrors") {
				return errors.New("refused")
			}
			return nil
		})
		if _, err := p.Call(t.Context(), configure); err != nil {
			t.Fatal(err)
		}
		use(p)
	}
	refresh := func(t *testing.T, p *Plugin) {
		t.Helper()
		if _, err := p.Call(t.Context(), Request{Method: "GET", Path: "/refresh"}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name          string
		refuses       bool
		atLeast, most int
	}{{"grows at every refresh", false, 3, 4}, {"the service refuses from now on", true, 2, 2}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var logins atomic.Int32
				run(t, func(context.Context) (json.RawMessage, error) {
					if logins.Add(1); tc.refuses && logins.Load() > 1 {
						return json.RawMessage(`{"status":401}`), nil
					}
					return json.RawMessage(`{"status":200}`), nil
				}, func(p *Plugin) {
					for range 12 {
						refresh(t, p)
						time.Sleep(2*time.Hour - time.Minute)
						synctest.Wait()
					}
					if n := int(logins.Load()); n < tc.atLeast || n > tc.most {
						t.Errorf("%d sign-ins in a day, want %d to %d", n, tc.atLeast, tc.most)
					}
					if !tc.refuses {
						return
					}
					// The owner saves settings that are taken again.
					before := logins.Load()
					tc.refuses = false
					if _, err := p.Call(t.Context(), configure); err != nil {
						t.Fatal(err)
					}
					refresh(t, p)
					time.Sleep(12 * time.Hour)
					synctest.Wait()
					if n := logins.Load() - before; n != 2 {
						t.Errorf("%d sign-ins after the owner saved, want theirs and one more", n)
					}
				})
			})
		})
	}
	t.Run("closed in the middle", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var logins atomic.Int32
			var ended atomic.Bool
			run(t, func(ctx context.Context) (json.RawMessage, error) {
				if logins.Add(1) == 1 {
					return json.RawMessage(`{"status":200}`), nil
				}
				<-ctx.Done()
				ended.Store(context.Cause(ctx) == context.Canceled)
				return nil, ctx.Err()
			}, func(p *Plugin) {
				refresh(t, p)
				for logins.Load() < 2 {
					time.Sleep(time.Second)
					synctest.Wait()
				}
				if err := p.Close(); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				p.svc.mu.Lock()
				defer p.svc.mu.Unlock()
				if !ended.Load() || len(p.svc.idle) != 0 || p.svc.live != 0 {
					t.Errorf("the sign-in ended=%v, %d instances idle, %d live", ended.Load(), len(p.svc.idle), p.svc.live)
				}
			})
		})
	})
}
