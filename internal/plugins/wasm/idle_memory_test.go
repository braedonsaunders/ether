package wasm

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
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

			passed.Store(int64(2 * poolIdleAge))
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
