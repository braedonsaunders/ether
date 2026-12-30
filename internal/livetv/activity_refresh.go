package livetv

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("livetv", 15, `CREATE TABLE livetv_refresh_leases(id TEXT PRIMARY KEY, holder TEXT NOT NULL, until_ms BIGINT NOT NULL);`)
}

const (
	clientIdleWindow    = 5 * time.Minute
	onDemandInUseWindow = 15 * time.Minute
)

func (s *Service) noteSourceUsedLocked(sourceID string) {
	if sourceID == "" {
		return
	}
	if s.sourceUsed == nil {
		s.sourceUsed = map[string]time.Time{}
	}
	s.sourceUsed[sourceID] = s.o.Now()
}

func (s *Service) sourceInUse(sourceID string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ss := range s.sessions {
		if ss.info.Channel.SourceID == sourceID && !ss.parked() {
			return true
		}
	}
	if !s.lastClientActivity.IsZero() && now.Sub(s.lastClientActivity) < onDemandInUseWindow {
		return true
	}
	if at, ok := s.sourceUsed[sourceID]; ok && now.Sub(at) < onDemandInUseWindow {
		return true
	}
	return false
}

func (s *Service) onDemandInterval(src Source) time.Duration {
	if src.Disabled || src.RefreshHours < 0 {
		return 0
	}
	k, ok := s.kindRegistry().Lookup(src.Kind)
	if !ok {
		return 0
	}
	od, ok := k.(OnDemandRefreshKind)
	if !ok {
		return 0
	}
	d := od.OnDemandRefreshInterval()
	if d <= 0 {
		return 0
	}
	return d
}

func onDemandNextRefresh(src Source, interval time.Duration) time.Time {
	next := src.UpdatedAt.Add(interval)
	if src.LastErrorAt != nil && src.LastErrorAt.After(src.UpdatedAt) {
		backoff := maxRefreshBackoff
		if n := max(src.RefreshFailures, 1); n <= 7 {
			backoff = min(interval<<(n-1), maxRefreshBackoff)
		}
		if retry := src.LastErrorAt.Add(backoff); retry.After(next) {
			next = retry
		}
	}
	return next.UTC()
}

func (s *Service) activityRefreshDue(src Source, now time.Time) bool {
	if od := s.onDemandInterval(src); od > 0 {
		return !now.Before(onDemandNextRefresh(src, od))
	}
	return activityRefreshDue(src, now)
}

// NoteClientActivity is called only after client authentication. It does no
// database or provider work. The joined refresh loop coalesces wakeups and serves
// requests from the last imported snapshot while an update is in progress.
func (s *Service) NoteClientActivity() {
	now := s.o.Now()
	s.mu.Lock()
	idle := (s.lastClientActivity.IsZero() || now.Sub(s.lastClientActivity) >= clientIdleWindow) && s.activeSessionCountLocked() == 0
	s.lastClientActivity = now
	s.mu.Unlock()
	if idle && s.serviceContext().Err() == nil {
		select {
		case s.activityWake <- struct{}{}:
		default:
		}
	}
}

func activityRefreshDue(src Source, now time.Time) bool {
	if _, enabled := refreshInterval(src); !enabled || src.ActivityRefreshMinutes <= 0 {
		return false
	}
	cooldown := time.Duration(max(30, src.ActivityRefreshMinutes)) * time.Minute
	next := src.UpdatedAt.Add(cooldown)
	if src.LastErrorAt != nil && src.LastErrorAt.After(src.UpdatedAt) {
		if retry, ok := nextRefresh(src, nil); ok && retry.After(next) {
			next = retry
		}
		if retry := src.LastErrorAt.Add(cooldown); retry.After(next) {
			next = retry
		}
	}
	return !now.Before(next)
}

// acquireRefresh admits one upstream refresh across nodes without holding a database
// transaction open during network I/O. While the refresh runs its lease is kept; that of
// a process that is gone runs out before an owner's edit gives up waiting for it.
func (s *Service) acquireRefresh(ctx context.Context, id string) (*refreshLease, error) {
	now := s.o.Now()
	l := &refreshLease{s: s, id: id, holder: keptLease + randomID(), until: now.Add(refreshLeaseTime), done: make(chan struct{})}
	// A database that is busy for long can hold up the keeping of a lease, but not this.
	s.refreshMu.Lock()
	if s.refreshing[id] != nil {
		s.refreshMu.Unlock()
		return nil, core.ErrNotAvailable
	}
	if s.refreshing == nil {
		s.refreshing = map[string]*refreshLease{}
	}
	s.refreshing[id] = l
	s.refreshMu.Unlock()
	take := func(where string, args ...any) (bool, error) {
		result, err := s.o.DB.ExecContext(ctx, `INSERT INTO livetv_refresh_leases(id,holder,until_ms) VALUES(?,?,?)
ON CONFLICT(id) DO UPDATE SET holder=excluded.holder,until_ms=excluded.until_ms WHERE livetv_refresh_leases.`+where,
			append([]any{id, l.holder, l.until.UnixMilli()}, args...)...)
		if err != nil {
			return false, err
		}
		n, err := result.RowsAffected()
		return n == 1, err
	}
	taken, err := take(`until_ms<=?`, now.UnixMilli())
	if err == nil && !taken {
		var left string
		if left, err = s.leaseLeftBehind(ctx, id); err == nil && left != "" {
			taken, err = take(`holder=?`, left)
		}
	}
	if err == nil && !taken {
		err = core.ErrNotAvailable
	}
	if err != nil {
		l.end()
		return nil, err
	}
	go l.keepUp()
	return l, nil
}

const (
	// refreshLeaseTime is what a lease lasts without being kept: less than an owner's
	// edit waits, and longer than two servers' clocks may differ.
	refreshLeaseTime = 75 * time.Second
	refreshLeaseKeep = 15 * time.Second

	// keptLease begins the holder of a lease that its refresh keeps. Ether up to 0.4.2
	// wrote others: they stand for wholeLeaseTime, also when nobody is left to end them.
	keptLease      = "kept-"
	wholeLeaseTime = refreshBudget + time.Minute
)

// leaseLeftBehind is the holder of a lease from before keptLease if no server that ran
// when it was taken runs any more. A server on SQLite is alone and registers nowhere.
func (s *Service) leaseLeftBehind(ctx context.Context, id string) (string, error) {
	var holder string
	var until int64
	err := s.o.DB.QueryRowContext(ctx, `SELECT holder,until_ms FROM livetv_refresh_leases WHERE id=?`, id).Scan(&holder, &until)
	if errors.Is(err, sql.ErrNoRows) || err == nil && strings.HasPrefix(holder, keptLease) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var runs bool
	err = s.o.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM cluster_nodes WHERE started_at<=? AND last_seen>`+store.ClockMillisSQL(store.DialectOf(s.o.DB))+`-?)`,
		until-wholeLeaseTime.Milliseconds(), refreshLeaseTime.Milliseconds()).Scan(&runs)
	if err != nil || runs {
		return "", err
	}
	return holder, nil
}

type refreshLease struct {
	s          *Service
	id, holder string
	done       chan struct{}
	mu         sync.Mutex
	until      time.Time
	lost       bool
}

// keepUp keeps the lease while the refresh runs.
func (l *refreshLease) keepUp() {
	tick := time.NewTicker(refreshLeaseKeep)
	defer tick.Stop()
	for {
		select {
		case <-l.done:
			return
		case <-tick.C:
		}
		ctx, cancel := context.WithTimeout(context.Background(), refreshLeaseKeep)
		err := l.keep(ctx)
		cancel()
		if err != nil {
			return
		}
	}
}

// keep makes the lease last if less than two thirds of it are left. It fails when
// another refresh has taken it. When the database is busy, a later call does it.
func (l *refreshLease) keep(ctx context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.s.o.Now()
	if !l.lost && l.until.Sub(now) > refreshLeaseTime*2/3 {
		return nil
	}
	until := now.Add(refreshLeaseTime)
	result, err := l.s.o.DB.ExecContext(ctx, `UPDATE livetv_refresh_leases SET until_ms=? WHERE id=? AND holder=?`, until.UnixMilli(), l.id, l.holder)
	if err != nil {
		return nil
	}
	if n, err := result.RowsAffected(); err == nil && n == 0 {
		l.lost = true
		return errSourceBusy
	}
	l.until = until
	return nil
}

// held refuses a write once another refresh has the source. This process may have stood
// still for as long as it takes to lose its lease, and what it read is then the older.
// The row stays locked until tx ends, so none can take it in between.
func (l *refreshLease) held(ctx context.Context, tx *sql.Tx) error {
	if l == nil {
		return nil
	}
	q := `SELECT holder FROM livetv_refresh_leases WHERE id=?`
	if store.DialectOf(l.s.o.DB) == store.Postgres {
		q += ` FOR UPDATE`
	}
	var holder string
	if err := tx.QueryRowContext(ctx, q, l.id).Scan(&holder); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if holder != l.holder {
		return errSourceBusy
	}
	return nil
}

func (l *refreshLease) end() {
	l.s.refreshMu.Lock()
	defer l.s.refreshMu.Unlock()
	if l.s.refreshing[l.id] == l {
		delete(l.s.refreshing, l.id)
		close(l.done)
	}
}

func (l *refreshLease) release() {
	defer l.end() // not before the row is gone: the next one here would find it
	// A lease left behind holds up the next refresh until it runs out, so a busy
	// database gets a few attempts, not one.
	for attempt := 0; attempt < 3; attempt++ {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, err := l.s.o.DB.ExecContext(cleanup, `DELETE FROM livetv_refresh_leases WHERE id=? AND holder=?`, l.id, l.holder)
		cancel()
		if err == nil {
			return
		}
		if attempt == 2 {
			l.s.o.Logger.Warn("Live TV source lease not released; it expires on its own", "sourceId", l.id, "error", err)
		}
	}
}

// errSourceBusy is what an owner edit gets while another import of the same
// source is still running after the edit waited for it.
var errSourceBusy = fmt.Errorf("this source is still updating; try again in a minute: %w", core.ErrNotAvailable)

// ownerEditLeaseWait is how long an owner edit waits for a running import
// of the same source.
var ownerEditLeaseWait = 90 * time.Second

// acquireRefreshWait is acquireRefresh for owner edits: a scheduled refresh
// of the same source is usually seconds from done, so the edit waits for it
// rather than failing at once.
func (s *Service) acquireRefreshWait(ctx context.Context, id string, wait time.Duration) (*refreshLease, error) {
	deadline := time.Now().Add(wait)
	for {
		lease, err := s.acquireRefresh(ctx, id)
		if !errors.Is(err, core.ErrNotAvailable) {
			return lease, err
		}
		if !time.Now().Before(deadline) {
			return nil, errSourceBusy
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}
