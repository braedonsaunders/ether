package app

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
)

func testStreamRuntime(bus clusterbus.Bus) *consoleStreamRuntime {
	return newConsoleStream(bus, slog.Default())
}

func subscribeConsoleTest(t *testing.T, rt *consoleStreamRuntime) <-chan admin.StreamEvent {
	t.Helper()
	ch, cancel := rt.hub.Subscribe(0)
	t.Cleanup(cancel)
	return ch
}

func receiveOne(t *testing.T, ch <-chan admin.StreamEvent) admin.StreamEvent {
	t.Helper()
	select {
	case ev := <-ch:
		return ev
	case <-time.After(3 * time.Second):
		t.Fatal("no console event arrived")
		return admin.StreamEvent{}
	}
}

func TestConsoleStreamPublishStandalone(t *testing.T) {
	rt := testStreamRuntime(nil)
	ch := subscribeConsoleTest(t, rt)
	if err := rt.Publish(context.Background(), admin.StreamNotice, map[string]any{"msg": "hi"}); err != nil {
		t.Fatal(err)
	}
	ev := receiveOne(t, ch)
	if ev.Type != admin.StreamNotice || !strings.Contains(string(ev.Data), "hi") {
		t.Fatalf("event %+v", ev)
	}
	if err := rt.Publish(context.Background(), "bogus.type", nil); err == nil {
		t.Fatal("expected an error for an unknown event type")
	}
}

func TestConsoleStreamClusterFanOut(t *testing.T) {
	hub := clusterbus.NewHub()
	nodeA, nodeB := hub.Node("a"), hub.Node("b")
	rtA, rtB := testStreamRuntime(nodeA), testStreamRuntime(nodeB)
	nodeA.Subscribe(consoleStreamTopic, rtA.onClusterEvent)
	nodeB.Subscribe(consoleStreamTopic, rtB.onClusterEvent)

	chA := subscribeConsoleTest(t, rtA)
	chB := subscribeConsoleTest(t, rtB)

	// A's own hub sees exactly one copy: the bus echoes to A, but A's
	// origin tag makes it skip its own message.
	if err := rtA.Publish(context.Background(), admin.StreamNotice, map[string]any{"msg": "fan"}); err != nil {
		t.Fatal(err)
	}
	ev := receiveOne(t, chA)
	if ev.ID != 1 {
		t.Fatalf("node A hub id %d, want exactly one local copy", ev.ID)
	}
	if ev := receiveOne(t, chB); ev.Type != admin.StreamNotice || !strings.Contains(string(ev.Data), "fan") {
		t.Fatalf("node B event %+v", ev)
	}
}

// A burst of changes is one snapshot and a second one at its end, a second later.
func TestConsoleStreamDashboardThrottle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt := testStreamRuntime(nil)
		defer rt.closeDashboard()
		ch := subscribeConsoleTest(t, rt)
		var builds atomic.Int64
		rt.SetDashboard(func(context.Context) map[string]any { return map[string]any{"n": builds.Add(1)} })
		for range 3 {
			rt.PublishDashboard()
		}
		synctest.Wait()
		for want := range int64(2) {
			if ev := receiveOne(t, ch); ev.Type != admin.StreamDashboard {
				t.Fatalf("event type %q, want dashboard", ev.Type)
			}
			if got := builds.Load(); got != want+1 {
				t.Fatalf("%d snapshots, want %d", got, want+1)
			}
		}
		time.Sleep(5 * time.Second)
		if got := builds.Load(); got != 2 {
			t.Fatalf("%d snapshots of one burst, want 2", got)
		}
	})
}

// Whoever changes something, often a player that tells its position, never waits for a
// snapshot or for the other servers, however long the database takes. A console here
// gets the change when it answers again.
func TestAChangeWaitsForNoDashboard(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		bus := &busyBus{free: make(chan struct{})}
		rt := testStreamRuntime(bus)
		ch := subscribeConsoleTest(t, rt)
		free := make(chan struct{})
		rt.SetDashboard(func(ctx context.Context) map[string]any {
			select {
			case <-ctx.Done():
			case <-free:
			}
			return map[string]any{}
		})
		// Each of these comes back while both still hang.
		rt.PublishSessions([]*core.PlaySession{{ID: "a"}})
		rt.PublishDashboard()
		if ev := receiveOne(t, ch); ev.Type != admin.StreamSessions {
			t.Fatalf("event %+v", ev)
		}
		synctest.Wait()
		rt.PublishSessions([]*core.PlaySession{{ID: "b"}})
		rt.PublishDashboard()
		if ev := receiveOne(t, ch); ev.Type != admin.StreamSessions {
			t.Fatalf("event %+v", ev)
		}
		// One that was cut off is not shown, and is tried again.
		time.Sleep(dashboardLimit + time.Second)
		select {
		case ev := <-ch:
			t.Fatalf("a snapshot that was cut off was shown: %+v", ev)
		default:
		}
		close(free)
		close(bus.free)
		if ev := receiveOne(t, ch); ev.Type != admin.StreamDashboard {
			t.Fatalf("event %+v", ev)
		}
		// The server closes although nothing answers.
		rt.SetDashboard(func(ctx context.Context) map[string]any { <-ctx.Done(); return nil })
		time.Sleep(2 * time.Second)
		rt.PublishDashboard()
		synctest.Wait()
		rt.closeDashboard()
	})
}

// busyBus keeps whoever publishes waiting until the database is free or it gives up.
type busyBus struct{ free chan struct{} }

func (b *busyBus) Publish(ctx context.Context, _ string, _ []byte) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-b.free:
		return nil
	}
}

func (*busyBus) Subscribe(string, func([]byte)) func() { return func() {} }

// Nothing is built while no console is open. The first one that connects gets what has
// changed since, also when it goes on where it was.
func TestNobodyListensNothingIsBuilt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt := testStreamRuntime(nil)
		defer rt.closeDashboard()
		var builds atomic.Int64
		rt.SetDashboard(func(context.Context) map[string]any { return map[string]any{"n": builds.Add(1)} })
		for range 5 {
			rt.PublishDashboard()
			time.Sleep(2 * time.Second)
		}
		if n := builds.Load(); n != 0 {
			t.Fatalf("%d snapshots for nobody", n)
		}
		for connected := range int64(2) {
			ch, cancel := rt.hub.Subscribe(0)
			if connected == 0 {
				if ev := receiveOne(t, ch); ev.Type != admin.StreamDashboard {
					t.Fatalf("event %+v", ev)
				}
			}
			time.Sleep(3 * time.Second)
			cancel()
			if n := builds.Load(); n != 1 {
				t.Fatalf("%d snapshots of one change", n)
			}
		}
	})
}

func TestCloseDrainsDashboardSnapshots(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt := testStreamRuntime(nil)
		subscribeConsoleTest(t, rt)
		started := make(chan struct{})
		release := make(chan struct{})
		var builds int
		rt.SetDashboard(func(context.Context) map[string]any {
			builds++
			if builds == 2 {
				close(started)
				<-release
			}
			return nil
		})
		a := &App{streamRT: rt}
		a.publishDashboard()
		synctest.Wait()
		a.publishDashboard()
		<-started
		a.publishDashboard() // Queue another trailing snapshot before closing.
		closed := make(chan struct{})
		go func() {
			a.Close()
			close(closed)
		}()
		synctest.Wait()
		select {
		case <-closed:
			t.Error("App.Close returned while the trailing snapshot was active")
		default:
		}
		a.publishDashboard()
		synctest.Wait()
		if builds != 2 || rt.dashTimer != nil {
			t.Error("dashboard publication admitted work during shutdown")
		}
		close(release)
		<-closed
	})
}

func TestConsoleStreamDashboardRebuildsPerNode(t *testing.T) {
	hub := clusterbus.NewHub()
	nodeA, nodeB := hub.Node("a"), hub.Node("b")
	rtA, rtB := testStreamRuntime(nodeA), testStreamRuntime(nodeB)
	nodeA.Subscribe(consoleStreamTopic, rtA.onClusterEvent)
	nodeB.Subscribe(consoleStreamTopic, rtB.onClusterEvent)
	local := "node a"
	rtA.SetDashboard(func(context.Context) map[string]any { return map[string]any{"pad": local} })
	rtB.SetDashboard(func(context.Context) map[string]any { return map[string]any{"pad": "rebuilt"} })

	chA := subscribeConsoleTest(t, rtA)
	chB := subscribeConsoleTest(t, rtB)
	rtA.PublishDashboard()
	evA := receiveOne(t, chA)
	var bodyA map[string]any
	if err := json.Unmarshal(evA.Data, &bodyA); err != nil || bodyA["pad"] != local {
		t.Fatalf("node A dashboard not built locally: %v", evA.Data)
	}
	evB := receiveOne(t, chB)
	var bodyB map[string]any
	if err := json.Unmarshal(evB.Data, &bodyB); err != nil || bodyB["pad"] != "rebuilt" {
		t.Fatalf("node B dashboard not rebuilt locally: %v", evB.Data)
	}
}

// A film runs on one server while the console is open on another one: it is shown there,
// and the first builds nothing.
func TestConsoleOnAnotherServerShowsTheChange(t *testing.T) {
	hub := clusterbus.NewHub()
	nodeA, nodeB := hub.Node("a"), hub.Node("b")
	rtA, rtB := testStreamRuntime(nodeA), testStreamRuntime(nodeB)
	t.Cleanup(rtA.closeDashboard)
	t.Cleanup(rtB.closeDashboard)
	nodeA.Subscribe(consoleStreamTopic, rtA.onClusterEvent)
	nodeB.Subscribe(consoleStreamTopic, rtB.onClusterEvent)
	rtA.SetDashboard(func(context.Context) map[string]any {
		t.Error("a snapshot for nobody")
		return nil
	})
	rtB.SetDashboard(func(context.Context) map[string]any { return map[string]any{"server": "b"} })
	ch := subscribeConsoleTest(t, rtB)
	if rtA.PublishSessions([]*core.PlaySession{{ID: "film"}}) {
		rtA.PublishDashboard()
	}
	got := map[string]bool{}
	for range 2 {
		got[receiveOne(t, ch).Type] = true
	}
	if !got[admin.StreamSessions] || !got[admin.StreamDashboard] {
		t.Fatalf("the console on the other server got %v", got)
	}
}

func TestConsoleStreamOversizeNonDashboardStaysLocal(t *testing.T) {
	hub := clusterbus.NewHub()
	nodeA, nodeB := hub.Node("a"), hub.Node("b")
	rtA, rtB := testStreamRuntime(nodeA), testStreamRuntime(nodeB)
	nodeA.Subscribe(consoleStreamTopic, rtA.onClusterEvent)
	nodeB.Subscribe(consoleStreamTopic, rtB.onClusterEvent)

	chA := subscribeConsoleTest(t, rtA)
	chB := subscribeConsoleTest(t, rtB)
	if err := rtA.Publish(context.Background(), admin.StreamNotice, map[string]any{"pad": strings.Repeat("y", 16*1024)}); err != nil {
		t.Fatal(err)
	}
	ev := receiveOne(t, chA)
	if ev.Type != admin.StreamNotice {
		t.Fatalf("local event type %q", ev.Type)
	}
	select {
	case ev := <-chB:
		t.Fatalf("oversize notice fanned out as %+v", ev)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestConsoleStreamRegistrySubscription(t *testing.T) {
	rt := testStreamRuntime(nil)
	reg := extend.New()
	a := &App{streamRT: rt, extendRT: &extendRuntime{registry: reg}}
	m := map[string]http.Handler{}
	a.consoleStreamHandlers(m)
	if _, ok := m["stream"]; !ok {
		t.Fatal("no stream handler mounted")
	}
	ch := subscribeConsoleTest(t, rt)
	if err := reg.Register(extend.Descriptor{
		Kind: extend.KindRankingStep, ID: "builtin", Owner: extend.Builtin, Label: extend.T("Resolution"),
	}); err != nil {
		t.Fatal(err)
	}
	ev := receiveOne(t, ch)
	if ev.Type != admin.StreamExtendChanged {
		t.Fatalf("event type %q, want extend.changed", ev.Type)
	}
	var body map[string]any
	if err := json.Unmarshal(ev.Data, &body); err != nil || body["version"] == nil {
		t.Fatalf("extend.changed body %v", ev.Data)
	}
}

// Overview and Activity refetch the live streams when the set changes, so an
// ended or idle-expired stream leaves both pages at once.
func TestConsoleStreamAnnouncesSessionChanges(t *testing.T) {
	rt := testStreamRuntime(nil)
	var ids atomic.Value
	ids.Store([]string{"a"})
	list := func() []*core.PlaySession {
		var out []*core.PlaySession
		for _, id := range ids.Load().([]string) {
			out = append(out, &core.PlaySession{ID: id})
		}
		return out
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, unsubscribe := rt.hub.Subscribe(0)
	defer unsubscribe()
	go rt.watchSessions(ctx, 5*time.Millisecond, list)
	time.Sleep(40 * time.Millisecond)
	select {
	case ev := <-ch:
		t.Fatalf("unchanged streams announced %+v", ev)
	default:
	}
	ids.Store([]string{})
	select {
	case ev := <-ch:
		if ev.Type != admin.StreamSessions {
			t.Fatalf("event %+v", ev)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("an ended stream was not announced")
	}
}

func TestConsoleStreamPublishSessionsTransitions(t *testing.T) {
	rt := testStreamRuntime(nil)
	rt.sessionsPrimed = true

	ch, unsubscribe := rt.hub.Subscribe(0)
	defer unsubscribe()

	if !rt.PublishSessions([]*core.PlaySession{{ID: "s1", TitleName: "Movie"}}) {
		t.Fatal("expected PublishSessions to report session start")
	}
	ev := <-ch
	if ev.Type != admin.StreamSessions {
		t.Fatalf("start event %+v", ev)
	}

	// Decision transition (Starting -> Direct play) emits sessions.changed.
	if !rt.PublishSessions([]*core.PlaySession{{ID: "s1", TitleName: "Movie", Decision: core.DecisionDirectPlay}}) {
		t.Fatal("expected PublishSessions to report decision change")
	}
	if ev = <-ch; ev.Type != admin.StreamSessions {
		t.Fatalf("decision event %+v", ev)
	}

	// First playhead arrival emits sessions.changed; steady-state progress ticks do not.
	off1 := int64(1000)
	if !rt.PublishSessions([]*core.PlaySession{{ID: "s1", TitleName: "Movie", Decision: core.DecisionDirectPlay, ViewerState: "playing", ViewOffset: &off1}}) {
		t.Fatal("expected PublishSessions to report first playhead")
	}
	if ev = <-ch; ev.Type != admin.StreamSessions {
		t.Fatalf("first offset event %+v", ev)
	}
	off2 := int64(5000)
	if rt.PublishSessions([]*core.PlaySession{{ID: "s1", TitleName: "Movie", Decision: core.DecisionDirectPlay, ViewerState: "playing", ViewOffset: &off2}}) {
		t.Fatal("steady-state progress tick should not emit sessions.changed")
	}
	select {
	case unexpected := <-ch:
		t.Fatalf("progress tick should not emit sessions.changed: %+v", unexpected)
	default:
	}
}
