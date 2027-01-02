package app

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"github.com/braedonsaunders/ether/internal/perftrace"
)

// consoleStreamTopic carries console events between nodes. Every node runs
// its own in-memory hub; an event raised on one node is forwarded here so
// consoles connected to another node see it too.
const consoleStreamTopic = "console:event"

// consoleWireEvent is the clusterbus envelope for one console event.
type consoleWireEvent struct {
	Type string          `json:"type"`
	Data json.RawMessage `json:"data,omitempty"`
}

// consoleStreamRuntime serves server-sent events to the owner console (WS2).
// Standalone servers use only the in-memory hub; clustered servers also fan
// events out over clusterbus.
type consoleStreamRuntime struct {
	hub *admin.StreamHub
	log *slog.Logger

	mu              sync.Mutex
	bus             clusterbus.Bus
	origin          string
	linked          bool
	lastSessionsSig string
	sessionsPrimed  bool

	// What other nodes still have to be told, and whether a goroutine tells them.
	signals    []string
	signalling bool

	dashboard   func(context.Context) map[string]any
	lastDash    time.Time
	dashTimer   *time.Timer
	dashRunning bool
	dashPending bool // consoles here don't show the newest yet
	dashRelay   bool // other nodes don't know yet

	closed bool
	stop   context.CancelFunc // of what runs
	base   context.Context
	work   sync.WaitGroup
}

// dashboardLimit ends the building of a dashboard that hangs. It is tried again.
const dashboardLimit = time.Minute

func (a *App) buildConsoleStream(ctx context.Context, cfg config.Config) (*consoleStreamRuntime, error) {
	r := newConsoleStream(nil, a.log.With("component", "console-stream"))
	r.sessionsPrimed = true
	return r, nil
}

func newConsoleStream(bus clusterbus.Bus, log *slog.Logger) *consoleStreamRuntime {
	r := &consoleStreamRuntime{hub: admin.NewStreamHub(), log: log, bus: bus, origin: clusterbus.NewOrigin()}
	r.base, r.stop = context.WithCancel(perftrace.WithOrigin(context.Background(), "console dashboard"))
	// A console that connects gets the changes nobody was there to see.
	r.hub.OnSubscribe(func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.startDashboardLocked()
	})
	return r
}

func (a *App) publishDashboard() {
	if a == nil || a.streamRT == nil {
		return
	}
	a.streamRT.PublishDashboard()
}

func (a *App) notifySessionsChanged() {
	if a == nil {
		return
	}
	if a.uploadBudget != nil {
		a.uploadBudget.OnSessionsChanged()
	}
	if a.streamRT == nil {
		return
	}
	owner := ownerPlayback{Playback: a.playback, app: a}
	if a.streamRT.PublishSessions(owner.localConsoleSessions()) {
		a.streamRT.PublishDashboard()
	}
}

// Subscribers reports how many console SSE clients are currently connected.
func (r *consoleStreamRuntime) Subscribers() int {
	if r == nil || r.hub == nil {
		return 0
	}
	return r.hub.Subscribers()
}

// SetDashboard installs the dashboard payload builder (the admin handler's
// snapshot of GET /api/dashboard). It must only run when pushing a change,
// never on a timer: an idle connection costs no database work.
func (r *consoleStreamRuntime) SetDashboard(build func(context.Context) map[string]any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dashboard = build
}

// Publish raises one console event on this node and, when clustered, on
// every other node. data is marshalled to JSON; a nil data becomes null.
// Unknown types are rejected so a typo never becomes a silent hole.
func (r *consoleStreamRuntime) Publish(ctx context.Context, typ string, data any) error {
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	if _, err := r.hub.Publish(typ, raw); err != nil {
		return err
	}
	return r.forward(ctx, typ, raw)
}

// forward raises an event of this node on every other node. It writes to the database.
func (r *consoleStreamRuntime) forward(ctx context.Context, typ string, data json.RawMessage) error {
	r.mu.Lock()
	bus, origin := r.bus, r.origin
	r.mu.Unlock()
	if bus == nil {
		return nil
	}
	wire, err := json.Marshal(consoleWireEvent{Type: typ, Data: data})
	if err != nil {
		return err
	}
	if len(wire) > cluster.MaxPayload {
		r.log.Warn("console event too large for cluster bus", "type", typ, "bytes", len(wire))
		return nil
	}
	fwd, cancel := context.WithTimeout(ctx, clusterbus.PublishTimeout)
	defer cancel()
	return bus.Publish(fwd, consoleStreamTopic, clusterbus.Tag(origin, wire))
}

// signalPeersLocked tells the other nodes that something changed, without its data, and
// doesn't keep its caller waiting. Caller must hold r.mu.
func (r *consoleStreamRuntime) signalPeersLocked(typ string) {
	if r.bus == nil || r.closed || slices.Contains(r.signals, typ) {
		return
	}
	r.signals = append(r.signals, typ)
	if r.signalling {
		return
	}
	r.signalling = true
	r.work.Go(func() {
		for {
			r.mu.Lock()
			if len(r.signals) == 0 || r.closed {
				r.signalling = false
				r.mu.Unlock()
				return
			}
			typ := r.signals[0]
			r.signals = r.signals[1:]
			r.mu.Unlock()
			if err := r.forward(r.base, typ, nil); err != nil && r.base.Err() == nil {
				r.log.Debug("could not tell the other servers about a change", "type", typ, "error", err)
			}
		}
	})
}

// PublishDashboard says that the dashboard changed, here and to the other nodes. It only
// marks it: whoever changed something, often a player, waits for no snapshot.
func (r *consoleStreamRuntime) PublishDashboard() {
	r.queueDashboard(true)
}

func (r *consoleStreamRuntime) queueDashboard(relay bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dashPending = true
	r.dashRelay = r.dashRelay || relay && r.bus != nil
	r.startDashboardLocked()
}

// startDashboardLocked begins what is left to do for the dashboard, once a second at most.
// Local and peer changes share one builder and one timer, so publications follow build
// start order. Without a console here nothing is built, and the change stays marked for
// the first one that connects. Caller must hold r.mu.
func (r *consoleStreamRuntime) startDashboardLocked() {
	build := r.dashPending && !r.dashRunning && r.dashboard != nil && r.hub.Subscribers() > 0
	if r.closed || r.dashTimer != nil || !build && !r.dashRelay {
		return
	}
	if wait := time.Second - time.Since(r.lastDash); wait > 0 {
		r.dashTimer = time.AfterFunc(wait, func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.dashTimer = nil
			r.startDashboardLocked()
		})
		return
	}
	r.lastDash = time.Now()
	if r.dashRelay {
		// Dashboard sections can be node-local: a peer builds its own.
		r.dashRelay = false
		r.signalPeersLocked(admin.StreamDashboard)
	}
	if !build {
		return
	}
	r.dashPending, r.dashRunning = false, true
	snapshot := r.dashboard
	r.work.Go(func() {
		ctx, cancel := context.WithTimeout(r.base, dashboardLimit)
		data := snapshot(ctx)
		whole := ctx.Err() == nil
		cancel()
		if raw, err := json.Marshal(data); err == nil && whole {
			_, _ = r.hub.Publish(admin.StreamDashboard, raw)
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		r.dashRunning = false
		r.dashPending = r.dashPending || !whole
		r.startDashboardLocked()
	})
}

// closeDashboard prevents new snapshots, ends the one that is being built and waits for
// it: it has access to the App's services and database.
func (r *consoleStreamRuntime) closeDashboard() {
	r.mu.Lock()
	r.closed = true
	if r.dashTimer != nil {
		r.dashTimer.Stop()
		r.dashTimer = nil
	}
	r.mu.Unlock()
	r.stop()
	r.work.Wait()
}

// PublishSessions announces live-stream changes immediately when the active
// session signature differs from the last observed snapshot.
func (r *consoleStreamRuntime) PublishSessions(sessions []*core.PlaySession) bool {
	sig := consoleSessionsSignature(sessions)
	r.mu.Lock()
	defer r.mu.Unlock()
	changed := !r.sessionsPrimed || sig != r.lastSessionsSig
	r.lastSessionsSig = sig
	r.sessionsPrimed = true
	if changed {
		_, _ = r.hub.Publish(admin.StreamSessions, nil)
		r.signalPeersLocked(admin.StreamSessions)
	}
	return changed
}

func (r *consoleStreamRuntime) onClusterEvent(payload []byte) {
	origin, msg := clusterbus.Untag(payload)
	r.mu.Lock()
	mine := origin == r.origin
	r.mu.Unlock()
	if mine {
		return
	}
	var wire consoleWireEvent
	if err := json.Unmarshal(msg, &wire); err != nil {
		return
	}
	if wire.Type == admin.StreamDashboard {
		r.queueDashboard(false)
		return
	}
	_, _ = r.hub.Publish(wire.Type, wire.Data)
}

// consoleStreamHandlers mounts GET /api/stream (WS2).
func (a *App) consoleStreamHandlers(m map[string]http.Handler) {
	rt := a.streamRT
	if rt == nil {
		return
	}
	rt.mu.Lock()
	if !rt.linked {
		rt.linked = true
		if a.extendRT != nil && a.extendRT.registry != nil {
			reg := a.extendRT.registry
			// Registry notifications are synchronous and Publish never
			// blocks, so subscribing inline is safe.
			_ = reg.Subscribe(func() {
				_ = rt.Publish(context.Background(), admin.StreamExtendChanged, map[string]any{"version": reg.Version()})
			})
		}
		if bus := a.clusterNode(); bus != nil {
			rt.bus = bus
			_ = bus.Subscribe(consoleStreamTopic, rt.onClusterEvent)
		}
	}
	rt.mu.Unlock()
	m["stream"] = route.Leaf(admin.StreamHandler(rt.hub))
}

// consoleSessionsEvery bounds how long a stream that started or ended takes
// to show on open consoles.
const consoleSessionsEvery = 2 * time.Second

// watchConsoleSessions tells open consoles when this node's set of live
// streams changes, so Overview and Activity drop an ended or idle-expired
// stream within seconds instead of at their next poll. It reads in-memory
// session snapshots only, and only while a console is connected. Other
// nodes run their own watcher; Publish forwards their events here.
func (a *App) watchConsoleSessions(ctx context.Context) {
	if a.streamRT == nil {
		return
	}
	owner := ownerPlayback{Playback: a.playback, app: a}
	a.streamRT.watchSessions(ctx, consoleSessionsEvery, owner.localConsoleSessions)
}

func (r *consoleStreamRuntime) watchSessions(ctx context.Context, every time.Duration, list func() []*core.PlaySession) {
	r.mu.Lock()
	unprimed := !r.sessionsPrimed
	r.mu.Unlock()
	if unprimed {
		sig := consoleSessionsSignature(list())
		r.mu.Lock()
		if !r.sessionsPrimed {
			r.lastSessionsSig = sig
			r.sessionsPrimed = true
		}
		r.mu.Unlock()
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if r.hub.Subscribers() == 0 {
			continue
		}
		if r.PublishSessions(list()) {
			r.PublishDashboard()
		}
	}
}

// consoleSessionsSignature identifies the visible state of live streams so
// starts, stops, decision changes, failovers and first playhead updates push
// immediately without churning on continuous byte counters.
func consoleSessionsSignature(sessions []*core.PlaySession) string {
	rows := make([]string, 0, len(sessions))
	for _, s := range sessions {
		if s == nil {
			continue
		}
		var liveChannel string
		if ch := s.LiveChannel; ch != nil {
			liveChannel = fmt.Sprintf("%s\t%s\t%s", ch.ID, ch.Name, ch.Number)
			if p := ch.Provider; p != nil {
				used := -1
				if p.LocalInUse != nil {
					used = *p.LocalInUse
				}
				liveChannel += fmt.Sprintf("\t%s\t%s\t%s\t%d\t%d\t%d\t%d", p.SourceName, p.LoginID, p.LoginLabel, p.LoginNumber, p.LoginSlot, p.LoginLimit, used)
			}
		}
		rel, origin := "", s.Origin
		if display := frontend.PlayingSourceDisplay(s); display != nil {
			rel, origin = display.ReleaseName, display.SourceOrigin
		}
		rows = append(rows, fmt.Sprintf("%s\t%d\t%s\t%s\t%s\t%t\t%t\t%s\t%s\t%t\t%d\t%s\t%s\t%s\t%s",
			s.ID, s.Key, s.TitleName, s.Decision, s.DecisionReason,
			s.DecisionVideoCopy, s.DecisionAudioCopy, s.Liveness, s.ViewerState,
			s.ViewOffset != nil, s.Failovers, origin, s.QualityFallback,
			rel, liveChannel))
	}
	sort.Strings(rows)
	return strings.Join(rows, "\n")
}
