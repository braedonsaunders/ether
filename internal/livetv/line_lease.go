package livetv

import (
	"context"
	"io"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// A server's place on a provider line is a row with an end. One loop moves the
// ends of all its streams' places forward, never back, so a write that is late,
// lost or overtaken can only keep a place longer. Each stream has a guard: the
// time until which this server may read, a margin before anybody else can have
// its line. The provider connection is closed there, whatever else waits.

const (
	// shortPlaceFor is how far ahead a place is written while another server can
	// take the stream over: the line is free soon after its server dies. A
	// recording needs every server that may claim it to keep it that short too
	// (shortJobs). Otherwise it is LoginPlaceFor.
	shortPlaceFor     = 6 * time.Second
	shortRenewEvery   = time.Second
	longRenewEvery    = 10 * time.Second
	renewRetry        = time.Second // after a renewal that failed
	placeGuardMargin  = 2 * time.Second
	placePeersAfter   = 600 * time.Millisecond
	placeWriteAtLeast = 5 * time.Second // however near the guard is
	unsharedCheck     = time.Second     // how often a passed guard is looked at where nobody else can take
)

type lineGuard struct{ until time.Time }

// The wall clock tells of a machine that slept, the other of a clock set back.
func (g *lineGuard) valid(now time.Time) bool {
	return g == nil || now.Before(g.until) && now.Round(0).Before(g.until.Round(0))
}

// placeSpan is how long a place is written for from now.
func (s *Service) placeSpan(ctx context.Context) time.Duration {
	// Transferable is one membership sample. The placement poll can still say
	// "alone" for five seconds after a capable peer has joined.
	takeover := s.o.Node != "" && (s.o.Transferable != nil && s.o.Transferable() || s.o.Transferable == nil && !s.alone())
	if !takeover {
		return LoginPlaceFor
	}
	if s.shortJobs() {
		return shortPlaceFor
	}
	if recorderOf(ctx) != nil {
		return LoginPlaceFor
	}
	// A recorder can join an existing relay or a broadcast without taking a
	// place of its own, so any recording here keeps them all long.
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ss := range s.sessions {
		if ss.recorder != nil {
			return LoginPlaceFor
		}
	}
	return shortPlaceFor
}

// unshared reports that no other server could use a line whose place ran out.
func (s *Service) unshared() bool {
	return s.alone() && (s.o.Transferable == nil || !s.o.Transferable())
}

func renewEvery(span time.Duration) time.Duration {
	if span == shortPlaceFor {
		return shortRenewEvery
	}
	return longRenewEvery
}

// holdPlace takes up a place that was claimed for span from claimed on.
func (s *Service) holdPlace(l *loginLease, claimed time.Time, span time.Duration) {
	p := &s.loginPool
	l.s = s
	l.ctx, l.cancel = context.WithCancel(s.serviceContext())
	p.mu.Lock()
	defer p.mu.Unlock()
	p.initLocked()
	l.ends, l.due = claimed.Add(span), claimed.Add(renewEvery(span))
	l.timer = time.AfterFunc(span, func() { s.guardDue(l) })
	l.unhook = context.AfterFunc(l.ctx, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		l.timer.Stop()
		if l.onLost != nil {
			l.onLost()
		}
	})
	s.guardLocked(l)
	p.live[l.key] = l
	if !p.running {
		p.running = true
		go s.renewPlaces(s.serviceContext())
	}
}

// guardLocked sets the guard by what the place counts until, saved or promised.
// Caller holds loginPool.mu.
func (s *Service) guardLocked(l *loginLease) {
	until := l.ends
	if l.promise.After(until) {
		until = l.promise
	}
	until = until.Add(-placeGuardMargin)
	l.guard.Store(&lineGuard{until})
	if l.timer != nil {
		l.timer.Reset(time.Until(until))
	}
}

// guardDue is the timer at the guard. It asks nothing and waits for nothing.
func (s *Service) guardDue(l *loginLease) {
	if l.ctx.Err() != nil || !l.mayRead() {
		return
	}
	s.loginPool.mu.Lock()
	defer s.loginPool.mu.Unlock()
	// Passed, and nobody else can have the line. Another server can join, though.
	if !l.guard.Load().valid(time.Now()) {
		l.timer.Reset(unsharedCheck)
	}
}

// stopWith gives the lease the way to stop its reader. A lease that was lost
// before there was one is refused: nobody would stop what it starts.
func (s *Service) stopWith(l *loginLease, stop context.CancelFunc) bool {
	if !l.mayRead() {
		return false
	}
	s.loginPool.mu.Lock()
	defer s.loginPool.mu.Unlock()
	if l.lost.Load() {
		return false
	}
	l.onLost = stop
	return true
}

// PlaceLeft is how much longer holder's place on a provider line stands, by the
// database's clock. With none left its server has closed its connection there, a
// margin ago, and another may claim the line.
func (s *Service) PlaceLeft(ctx context.Context, holder string) (time.Duration, error) {
	query, args := "SELECT COALESCE(MAX(until_ms),0)-? FROM livetv_login_slots WHERE holder=?", []any{time.Now().UnixMilli(), holder}
	if s.o.Node != "" && store.DialectOf(s.o.DB) == store.Postgres {
		query, args = "SELECT COALESCE(MAX(until_ms),0)-"+store.ClockMillisSQL(store.Postgres)+" FROM livetv_login_slots WHERE holder=?", []any{holder}
	}
	var ms int64
	err := s.o.DB.QueryRowContext(ctx, query, args...).Scan(&ms)
	return time.Duration(ms) * time.Millisecond, err
}

// mayRead reports whether this server may still read on the line, and closes its
// connections when it may not. The read side asks too: after a process was
// frozen the timer may not have run yet.
func (l *loginLease) mayRead() bool {
	if l == nil {
		return true
	}
	if l.lost.Load() {
		return false
	}
	if l.guard.Load().valid(time.Now()) || l.s.unshared() {
		return true
	}
	l.s.loseLine(l, false)
	return false
}

func (s *Service) loseLine(l *loginLease, taken bool) {
	if l.job != nil {
		s.logger().Warn("recording stopped here: this server could not keep its job", "channel", l.job.channel, "taken", taken)
	} else {
		s.logger().Warn("live stream ended: its provider connection was lost", "source", l.source, "taken", taken)
	}
	s.fenceLogin(l)
}

// fenceLogin ends all reading on the line at once. It waits for nothing: the taps
// are closed behind it.
func (s *Service) fenceLogin(l *loginLease) {
	p := &s.loginPool
	p.mu.Lock()
	if l.lost.Swap(true) {
		p.mu.Unlock()
		return
	}
	if l.onLost != nil {
		l.onLost()
	}
	grants := make([]*inputGrant, 0, len(l.grants))
	for g := range l.grants {
		g.cancel()
		grants = append(grants, g)
	}
	p.mu.Unlock()
	if l.cancel != nil {
		l.unhook()
		l.timer.Stop()
		l.cancel() // the provider requests opened under it
	}
	if len(grants) > 0 {
		go func() {
			for _, g := range grants {
				s.inputRelay.taps.release(g)
			}
		}()
	}
}

// renewPlaces is the one loop that keeps the places of this server's streams.
// Rounds start on time whatever the earlier ones do.
func (s *Service) renewPlaces(ctx context.Context) {
	p := &s.loginPool
	ticker := time.NewTicker(shortRenewEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
		p.mu.Lock()
		if len(p.live) == 0 || ctx.Err() != nil {
			p.running = false
			p.mu.Unlock()
			return
		}
		p.mu.Unlock()
		for round, leases := range s.duePlaces(time.Now().Add(shortRenewEvery / 2)) {
			go s.renewRound(ctx, leases, round.span)
		}
	}
}

// renewNow writes all places at once and returns when that is done or failed.
func (s *Service) renewNow(ctx context.Context) {
	var rounds sync.WaitGroup
	for round, leases := range s.duePlaces(time.Time{}) {
		rounds.Go(func() { s.renewRound(ctx, leases, round.span) })
	}
	rounds.Wait()
}

// placeKind is what one write takes: lines and jobs are rows of different tables.
type placeKind struct {
	span time.Duration
	job  bool
}

// duePlaces are the streams and recordings due by then, all of them for a zero time, by
// what one write takes.
func (s *Service) duePlaces(by time.Time) map[placeKind][]*loginLease {
	p := &s.loginPool
	here, jobs, short := s.placeSpan(context.Background()), s.jobSpan(), s.shortJobs()
	p.mu.Lock()
	defer p.mu.Unlock()
	out := map[placeKind][]*loginLease{}
	now := time.Now()
	for _, l := range p.live {
		if l.lost.Load() || !by.IsZero() && l.due.After(by) {
			continue
		}
		kind := placeKind{span: here}
		if l.job != nil {
			kind = placeKind{span: jobs, job: true}
		} else if l.recorders > 0 && !short { // a recording keeps it between two starts
			kind.span = LoginPlaceFor
		}
		l.due = now.Add(renewEvery(kind.span))
		out[kind] = append(out[kind], l)
	}
	return out
}

type placeWrite struct {
	held  []string
	wrote time.Duration
	err   error
}

// renewRound writes a later end for these places. The write may take until the
// guard; the other servers are asked beside it when it is slow or fails.
func (s *Service) renewRound(ctx context.Context, leases []*loginLease, span time.Duration) {
	start := time.Now()
	until := start.Add(placeWriteAtLeast)
	holders := make([]string, len(leases))
	for i, l := range leases {
		holders[i] = l.holder
		if g := l.guard.Load(); g != nil && g.until.After(until) {
			until = g.until
		}
	}
	call, cancel := context.WithDeadline(ctx, until)
	defer cancel()
	own, peers := make(chan placeWrite, 1), make(chan placeWrite, 1)
	go func() {
		held, err := s.extendPlaces(call, s.o.DB, holders, span)
		own <- placeWrite{held: held, wrote: span, err: err}
	}()
	var later <-chan time.Time
	if s.o.AskRenewal != nil {
		timer := time.NewTimer(placePeersAfter)
		defer timer.Stop()
		later = timer.C
	}
	waiting := 1
	ask := func() {
		later = nil
		waiting++
		go func() {
			held, wrote := s.o.AskRenewal(call, holders, span)
			peers <- placeWrite{held: held, wrote: wrote}
		}()
	}
	for waiting > 0 {
		select {
		case a := <-own:
			waiting--
			if a.err == nil {
				s.placesWritten(leases, a.held, start, a.wrote)
				return
			}
			if ctx.Err() != nil {
				return
			}
			s.placesFailed(leases, start, a.err)
			if later != nil {
				ask()
			}
		case <-later:
			ask()
		case a := <-peers:
			waiting--
			if a.wrote > 0 {
				s.placesWritten(leases, a.held, start, a.wrote)
				return
			}
			// None of them reaches the database either, and all promise.
			s.keepPromised(a.held, start.Add(span))
		}
	}
}

// placesWritten takes a saved write of span that began at start. It names the
// places that are still this server's.
func (s *Service) placesWritten(leases []*loginLease, held []string, start time.Time, span time.Duration) {
	p := &s.loginPool
	open, end := s.unshared(), start.Add(span)
	var lost []*loginLease
	p.mu.Lock()
	for _, l := range leases {
		if p.live[l.key] != l || l.lost.Load() {
			continue
		}
		if l.job != nil && l.job.leaving.Load() && !slices.Contains(held, l.holder) {
			continue
		}
		// A guard that passed has ended the reading; no answer brings it back.
		if !slices.Contains(held, l.holder) || !open && !l.guard.Load().valid(time.Now()) {
			lost = append(lost, l)
			continue
		}
		l.failing = false
		if end.After(l.ends) {
			l.ends = end
			s.guardLocked(l)
		}
	}
	p.mu.Unlock()
	for _, l := range lost {
		s.loseLine(l, !slices.Contains(held, l.holder))
	}
}

func (s *Service) placesFailed(leases []*loginLease, start time.Time, err error) {
	p := &s.loginPool
	p.mu.Lock()
	defer p.mu.Unlock()
	retry := time.Now().Add(renewRetry)
	for _, l := range leases {
		// A failure only brings the next round forward. Overlapping rounds fail
		// one after another, and none may hold back the ones that follow.
		if retry.Before(l.due) {
			l.due = retry
		}
		if !l.failing {
			l.failing = true
			s.logger().Warn("live stream's provider connection could not be renewed; trying again", "source", l.source, "took", time.Since(start), "error", err)
		}
	}
}

// keepPromised notes that the other servers keep these places until then, as none
// of them reaches the database. It counts for a line that was read without a gap.
func (s *Service) keepPromised(holders []string, until time.Time) {
	p := &s.loginPool
	open := s.unshared()
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, l := range p.live {
		if !l.lost.Load() && slices.Contains(holders, l.holder) && until.After(l.promise) && (open || l.guard.Load().valid(time.Now())) {
			l.promise = until
			s.guardLocked(l)
		}
	}
}

// placeEnd is the SQL for the end of a place span from now by the database's
// clock, never an earlier one than it has, and the value it takes.
func (s *Service) placeEnd(span time.Duration) (string, int64) {
	if store.DialectOf(s.o.DB) == store.Postgres {
		return "GREATEST(until_ms, " + store.ClockMillisSQL(store.Postgres) + " + ?)", span.Milliseconds()
	}
	return "MAX(until_ms, ?)", time.Now().Add(span).UnixMilli()
}

// extendPlaces moves the end of each named place that is still there, and names
// those.
func (s *Service) extendPlaces(ctx context.Context, q store.Querier, holders []string, span time.Duration) ([]string, error) {
	if len(holders) == 0 {
		return nil, nil
	}
	if jobGeneration(holders[0]) != "" { // one write is all lines or all jobs
		return s.extendJobs(ctx, holders, span)
	}
	end, at := s.placeEnd(span)
	args := []any{at}
	for _, holder := range holders {
		args = append(args, holder)
	}
	rows, err := q.QueryContext(ctx, "UPDATE livetv_login_slots SET until_ms="+end+" WHERE holder IN ("+store.Placeholders(len(holders))+") RETURNING holder", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var held []string
	for rows.Next() {
		var holder string
		if err := rows.Scan(&holder); err != nil {
			return nil, err
		}
		held = append(held, holder)
	}
	return held, rows.Err()
}

// RenewViewerPlaces writes the places of another server that can't reach the
// database, for the length it asks for, and tells which one that was.
func (s *Service) RenewViewerPlaces(ctx context.Context, node string, holders []string, span time.Duration) ([]string, time.Duration, error) {
	if span != shortPlaceFor {
		span = LoginPlaceFor
		if len(holders) > 0 && jobGeneration(holders[0]) != "" {
			span = dvrLeaseFor
		}
	}
	holders = slices.DeleteFunc(slices.Clone(holders), func(h string) bool { return node == "" || holderNode(h) != node })
	held, err := s.extendPlaces(ctx, s.o.DB, holders, span)
	return held, span, err
}

// ViewerLogin returns only the opaque claim on the line. A login shared by
// several viewers has one claim.
func (s *Service) ViewerLogin(id string) string {
	s.mu.Lock()
	ss := s.sessions[id]
	s.mu.Unlock()
	if s.o.Node == "" || ss == nil || ss.recorder != nil {
		return ""
	}
	ss.mu.Lock()
	input := ss.servingProviderLocked()
	ss.mu.Unlock()
	if input == nil {
		return ""
	}
	l := input.active.lease
	if l == nil || l.lost.Load() {
		return ""
	}
	return l.holder
}

// bind ends ctx, and with it a provider connection opened under it, once this
// server may no longer read the line: a blocked read too.
func (l *loginLease) bind(ctx context.Context) (context.Context, func()) {
	if l == nil || l.ctx == nil {
		return ctx, func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(l.ctx, cancel)
	return ctx, func() { stop(); cancel() }
}

type guardedProviderBody struct {
	io.ReadCloser
	l      *loginLease
	unbind func()
}

func (l *loginLease) guardBody(body io.ReadCloser, unbind func()) io.ReadCloser {
	if l == nil {
		return body
	}
	return guardedProviderBody{body, l, unbind}
}

func (b guardedProviderBody) Read(data []byte) (int, error) {
	if !b.l.mayRead() {
		b.Close()
		return 0, ErrProviderBusy
	}
	return b.ReadCloser.Read(data)
}

func (b guardedProviderBody) Close() error {
	err := b.ReadCloser.Close()
	b.unbind()
	return err
}

// send makes a request to the provider on this line: the connection and the
// reading of its answer end with the right to the line.
func (l *loginLease) send(client *http.Client, req *http.Request) (*http.Response, error) {
	ctx, unbind := l.bind(req.Context())
	res, err := client.Do(req.WithContext(ctx))
	if err != nil {
		unbind()
		return res, err
	}
	res.Body = l.guardBody(res.Body, unbind)
	return res, nil
}
