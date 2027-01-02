package debrid

import (
	"context"
	"fmt"
	"slices"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
)

// errPlaySpread takes a queued read off a full server; rangeGet sends it to the
// server its title moved to.
var errPlaySpread = fmt.Errorf("debrid: play moved to a quieter server: %w", ErrTransient)

// edgeWantedKey carries a func() bool that is asked once more before a
// search moves the title to the server it found.
type edgeWantedKey struct{}

const (
	spreadSearching int32 = iota
	spreadMoving          // a quieter server delivered its sample first
	spreadStaying         // the title's own server had a connection first
)

// spreadSearch looks for a quieter server while reads of a new play queue for
// their own. Whichever answers first wins.
type spreadSearch struct {
	state atomic.Int32
	reads atomic.Int32       // that queue for the title's own server
	stop  context.CancelFunc // ends the search
	moved context.Context    // ends when the title has moved
}

// stay ends the search: the title's own server serves it.
func (s *spreadSearch) stay() {
	if s.state.CompareAndSwap(spreadSearching, spreadStaying) {
		s.stop()
	}
}

// spreads reports an account whose owner lets new plays move off a full server.
func (e *Engine) spreads(p Payload) bool {
	if p.Kind != config.DebridTorBox || p.URL == "" || p.IsDirect() || p.IsPluginProvider() || e.svc == nil || e.backoff == nil {
		return false
	}
	account := e.svc.entryByID(p.Provider)
	return account != nil && account.config().SpreadPlays
}

// budget names the connection budget a request to addr counts against. An
// account that spreads its plays has one for each server: with a common one, a
// full server would use it up, and a title would wait on the next server too.
// An account with more connections has none: its servers' limit is the budget.
func (e *Engine) budget(p Payload, addr string) string {
	switch {
	case addr == "":
		return mediaBudget
	case e.moreConnections(p.Provider, mediaHostKind(addr)):
		return ""
	case e.spreads(p):
		return mediaBudget + " " + addr
	}
	return mediaBudget
}

// moreConnections reports an account of that kind whose owner raised the limit
// of each of its servers.
func (e *Engine) moreConnections(provider, kind string) bool {
	if kind == "" || e.svc == nil {
		return false
	}
	account := e.svc.entryByID(provider)
	if account == nil {
		return false
	}
	c := account.config()
	return c.Kind == kind && c.MoreConnections
}

// moreConnectionsTo is the raised limit of a provider's server while an account
// has it, or 0. Providers count the connections of a server, not of an account.
func (e *Engine) moreConnectionsTo(addr string) int {
	kind := mediaHostKind(addr)
	if kind == "" || !slices.ContainsFunc(e.svc.active(), func(account *entry) bool { return e.moreConnections(account.config().ID, kind) }) {
		return 0
	}
	return moreHostConnections[kind]
}

// spreadTotal is the budget that requests with a budget for each server also
// count against together. TorBox once allowed 16 connections from one address
// (changelog v3.5) and has not said whether that still holds.
const (
	spreadTotal            = mediaBudget + " total"
	spreadTotalConnections = 16
)

// mediaSlot waits for a connection of the budget, and of the common total if
// the budget is for one server.
func (e *Engine) mediaSlot(ctx context.Context, budget string, urgent func() bool, preempt context.CancelFunc) (func(), error) {
	server, err := e.mediaGate.acquire(ctx, budget, urgent, preempt)
	if err != nil || budget == mediaBudget || budget == "" {
		return server, err
	}
	total, err := e.mediaGate.acquire(ctx, spreadTotal, urgent, preempt)
	if err != nil {
		server()
		return nil, err
	}
	return func() { total(); server() }, nil
}

// tryMediaSlot is mediaSlot without the wait.
func (e *Engine) tryMediaSlot(budget string) (func(), bool) {
	server, ok := e.mediaGate.tryAcquire(budget)
	if !ok || budget == mediaBudget || budget == "" {
		return server, ok
	}
	total, ok := e.mediaGate.tryAcquire(spreadTotal)
	if !ok {
		server()
		return nil, false
	}
	return func() { total(); server() }, true
}

// budgetOf is budget for the title that a request reads.
func (e *Engine) budgetOf(ctx context.Context, addr string) string {
	f, _ := ctx.Value(fileWarmYieldKey{}).(*remoteFile)
	if f == nil {
		return mediaBudget
	}
	p, _ := f.payload()
	return e.budget(p, addr)
}

// newPlay lets a pressed Play move until its server serves it. A title that
// somebody is already playing stays where it is.
func (f *remoteFile) newPlay() {
	if f.playback.Load() > 0 {
		return
	}
	f.mu.Lock()
	f.maySpread = true
	f.mu.Unlock()
}

// servedHere keeps a title on the server that had a connection for it.
func (f *remoteFile) servedHere() {
	f.mu.Lock()
	f.maySpread = false
	f.mu.Unlock()
}

// spreadWhileQueued is called before a read asks for a connection to addr. If
// the read of a new play would have to wait, a search for a quieter server runs
// meanwhile, and the returned context ends when the title has moved there. The
// caller reports whether its own server had a connection; the answer is whether
// the read has to go to the new server instead.
func (e *Engine) spreadWhileQueued(ctx context.Context, addr string) (context.Context, func(admitted bool) bool) {
	none := func(bool) bool { return false }
	f, _ := ctx.Value(fileWarmYieldKey{}).(*remoteFile)
	if f == nil || !providerPlayback(ctx) {
		return ctx, none
	}
	if !e.gate.full(addr) {
		f.servedHere()
		return ctx, none
	}
	s := f.spreadFrom(addr)
	if s == nil {
		return ctx, none
	}
	s.reads.Add(1)
	queued, cancel := context.WithCancel(ctx)
	unhook := context.AfterFunc(s.moved, cancel)
	return queued, func(admitted bool) bool {
		unhook()
		cancel()
		if last := s.reads.Add(-1) == 0; admitted || last && s.moved.Err() == nil {
			s.stay() // served, or nobody waits any more
		}
		return !admitted && s.moved.Err() != nil && ctx.Err() == nil
	}
}

// spreadFrom returns the running search for this title, or starts the one a new
// play may have. It is nil when the title stays on its server.
func (f *remoteFile) spreadFrom(addr string) *spreadSearch {
	p, _ := f.payload()
	if dialAddr(p.URL) != addr || !f.e.spreads(p) {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if s := f.spread; s != nil && s.state.Load() == spreadSearching {
		return s
	}
	if !f.maySpread || f.ctx.Err() != nil || f.closed || f.discovering || f.routeDegraded {
		return nil
	}
	select {
	case f.rerouteSem <- struct{}{}:
	default: // a recovery is already looking for a server
		return nil
	}
	f.maySpread = false
	// The servers this account has used are tested one by one, each with a
	// probe's time, for as long as a read queues. A connection to the title's
	// own server ends the search at once, as does closing the title or a new
	// link.
	ctx, cancel := context.WithCancel(context.WithValue(f.ctx, edgeDiscoveryKey{}, true))
	moved, markMoved := context.WithCancel(context.Background())
	s := &spreadSearch{stop: cancel, moved: moved}
	f.spread, f.discovering, f.huntCancel = s, true, cancel
	seq := f.huntSeq
	f.huntSeq++
	go func() {
		defer cancel()
		if f.moveToQuieter(ctx, p, s) {
			markMoved()
		} else {
			s.state.CompareAndSwap(spreadSearching, spreadStaying)
		}
		f.mu.Lock()
		<-f.rerouteSem
		f.discovering = false
		if seq == f.huntSeq-1 {
			f.huntCancel = nil
		}
		f.mu.Unlock()
	}()
	return s
}

// moveToQuieter finds a server with a free connection the way a discovery does.
// If none has one, it waits for all servers in use at once and tests whichever
// has a connection first, for as long as the title queues for its own.
func (f *remoteFile) moveToQuieter(ctx context.Context, p Payload, s *spreadSearch) bool {
	_, gen := f.payload()
	servers := make(map[string]string) // address -> visit key
	for _, host := range append(f.e.recent.freshest(p.Provider, "", nil, f.e.now()), f.e.svc.knownCDNHosts(ctx, p.Provider)...) {
		if u := withHost(p.URL, host); u != "" && dialAddr(u) != dialAddr(p.URL) {
			servers[dialAddr(u)] = p.Provider + "|" + u
		}
	}
	ctx = context.WithValue(ctx, edgeWantedKey{}, func() bool {
		return s.state.CompareAndSwap(spreadSearching, spreadMoving)
	})
	tested := make(map[string]bool)
	test := func(wanted func(addr string) bool) bool {
		visit := make(map[string]bool)
		for addr, key := range servers {
			visit[key] = tested[key] || !wanted(addr)
		}
		_, moved := f.rerouteWave(ctx, p.URL, func(u string) bool { return u != "" }, 0, visit, false, max(1, len(servers)))
		for addr, key := range servers {
			tested[key] = tested[key] || visit[key] && wanted(addr)
		}
		if moved {
			now, _ := f.payload()
			f.e.log.Info("debrid play moved to a quieter media host", "release", f.id,
				"busyHost", urlHost(p.URL), "host", urlHost(now.URL))
		}
		return moved
	}
	if !f.e.mediaGate.full(spreadTotal) {
		free := make(map[string]bool)
		for addr := range servers {
			free[addr] = !f.e.gate.full(addr)
		}
		if test(func(addr string) bool { return free[addr] }) {
			return true
		}
	}
	for {
		if _, now := f.payload(); now != gen || ctx.Err() != nil || s.state.Load() != spreadSearching {
			return false
		}
		var busy []string
		for addr, key := range servers {
			if !tested[key] && f.e.gate.inUse(addr) {
				busy = append(busy, addr)
			}
		}
		if len(busy) == 0 {
			return false
		}
		conn := f.e.firstFree(ctx, p, busy)
		if conn == nil {
			return false
		}
		if test(func(addr string) bool { return addr == conn.addr }) {
			f.reserve(conn)
			return true
		}
		conn.release()
		tested[servers[conn.addr]] = true
	}
}

// reservedConn is a connection held for a title on the server it moves to.
type reservedConn struct {
	addr    string
	release func()
}

// firstFree waits for a connection to any of the servers and returns the first.
// It takes none away from who reads there.
func (e *Engine) firstFree(ctx context.Context, p Payload, addrs []string) *reservedConn {
	ctx, cancel := context.WithCancel(context.WithValue(ctx, gateReadKey{}, gateRead{patient: true}))
	defer cancel()
	first := make(chan *reservedConn)
	waiting := func() bool { return true }
	for _, addr := range addrs {
		go func() {
			host, err := e.gate.acquire(ctx, addr, waiting)
			if err != nil {
				return
			}
			shared, err := e.mediaSlot(ctx, e.budget(p, addr), waiting, nil)
			if err != nil {
				host()
				return
			}
			conn := &reservedConn{addr: addr, release: func() { host(); shared() }}
			select {
			case first <- conn:
			case <-ctx.Done():
				conn.release()
			}
		}()
	}
	select {
	case conn := <-first:
		return conn
	case <-ctx.Done():
		return nil
	}
}

// reserve keeps the connection for the read that follows the title to its new
// server, which would otherwise queue there again. Nobody came for it: it goes
// back after a probe's time.
func (f *remoteFile) reserve(conn *reservedConn) {
	if old := f.reserved.Swap(conn); old != nil {
		old.release()
	}
	time.AfterFunc(edgeProbeBudget, func() {
		if f.reserved.CompareAndSwap(conn, nil) {
			conn.release()
		}
	})
}

// takeReserved hands that connection to a read of the title.
func (e *Engine) takeReserved(ctx context.Context, addr string) (release func(), ok bool) {
	f, _ := ctx.Value(fileWarmYieldKey{}).(*remoteFile)
	if f == nil || !providerPlayback(ctx) {
		return nil, false
	}
	conn := f.reserved.Load()
	if conn == nil || conn.addr != addr || !f.reserved.CompareAndSwap(conn, nil) {
		return nil, false
	}
	return conn.release, true
}
