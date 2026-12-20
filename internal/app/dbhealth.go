package app

import (
	"context"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/startup"
	"github.com/braedonsaunders/ether/internal/store"
)

// databaseHealth is shared-database connectivity as the owner UI shows
// it: GET /ether/api/cluster/ (field "database") and
// GET /ether/api/status/database.
type databaseHealth struct {
	Engine string `json:"engine,omitempty"`
	// Clustered is false on a standalone (SQLite) server, which reports
	// nothing else.
	Clustered bool `json:"clustered"`
	// State is "ok", "degraded" (unreachable; writes are being held) or
	// "recovering" (reachable again; held writes are being written).
	State     string     `json:"state"`
	Reachable bool       `json:"reachable"`
	DownSince *time.Time `json:"downSince,omitempty"`
	LastError string     `json:"lastError,omitempty"`
	// LastHeartbeat is this node's last successful cluster heartbeat.
	LastHeartbeat *time.Time `json:"lastHeartbeat,omitempty"`
	// Held is the number of writes (watch progress, resume points, play
	// records) kept in memory until the database answers; Dropped counts
	// writes discarded because an outbox was full.
	Held     int                  `json:"held"`
	Dropped  int64                `json:"dropped,omitempty"`
	Outboxes []store.OutboxStatus `json:"outboxes,omitempty"`
	// Message is a one-line summary for the owner.
	Message string `json:"message,omitempty"`
	// Integrity is the last SQLite check for damage in this process.
	// Checks run during maintenance, on demand, or after a restore.
	Integrity *store.Integrity    `json:"integrity,omitempty"`
	SQLite    *store.SQLiteHealth `json:"sqlite,omitempty"`
	// Upgrade is set while an upgrade is finishing after the server started
	// listening. The server answers every request meanwhile.
	Upgrade *databaseUpgrade `json:"upgrade,omitempty"`
}

// databaseUpgrade is how far the part of an upgrade that finishes after the
// server listens has come: Done of its Steps are complete. Both are zero
// while only the copy of the database from before the upgrade is written.
type databaseUpgrade struct {
	Steps int `json:"steps"`
	Done  int `json:"done"`
}

func (a *App) databaseUpgrade() *databaseUpgrade {
	// The progress is counted in memory; this reads no rows.
	status := store.UpgradeProgress(context.Background(), a.db)
	if !status.Pending() {
		return nil
	}
	return &databaseUpgrade{Steps: status.Steps, Done: status.Done}
}

func (a *App) databaseHealth() databaseHealth {
	if a.dbAvail == nil {
		h := databaseHealth{Engine: "sqlite", State: "ok", Reachable: true, Integrity: a.integrity.Load(), SQLite: a.sqliteHealth(), Upgrade: a.databaseUpgrade()}
		if h.SQLite != nil {
			h.State, h.Reachable = h.SQLite.State, h.SQLite.State == "ok"
		}
		if h.Integrity != nil && !h.Integrity.OK {
			h.State = "degraded"
		}
		return h
	}
	h := databaseHealth{Engine: "postgres", Clustered: a.clustered(), Upgrade: a.databaseUpgrade()}
	av := a.dbAvail.State()
	h.Reachable, h.LastError = av.Reachable, av.LastError
	if !av.DownSince.IsZero() {
		t := av.DownSince
		h.DownSince = &t
	}
	if pg, ok := a.cluster.(*cluster.Postgres); ok {
		if t := pg.Health().LastHeartbeat; !t.IsZero() {
			h.LastHeartbeat = &t
		}
	}
	add := func(st store.OutboxStatus, ok bool) {
		if !ok {
			return
		}
		h.Outboxes = append(h.Outboxes, st)
		h.Held += st.Depth
		h.Dropped += st.Dropped
	}
	if a.state != nil {
		add(a.state.OutboxStatus())
	}
	if a.playback != nil {
		add(a.playback.ResumeOutboxStatus())
	}
	if a.stats != nil {
		add(a.stats.OutboxStatus())
	}
	switch {
	case !h.Reachable:
		h.State = "degraded"
		h.Message = fmt.Sprintf("Database unreachable since %s — active streams continue and progress is being held (%d pending).",
			h.DownSince.Local().Format("15:04:05"), h.Held)
	case h.Held > 0:
		h.State = "recovering"
		h.Message = fmt.Sprintf("Database reachable again — writing %d held updates.", h.Held)
	default:
		h.State = "ok"
	}
	return h
}

func (a *App) sqliteHealth() *store.SQLiteHealth {
	if a.sqliteMonitor == nil {
		return nil
	}
	h := a.sqliteMonitor.Snapshot()
	return &h
}

func (a *App) sqliteLiveness() *store.SQLiteHealth {
	if a.sqliteMonitor == nil {
		return nil
	}
	h := a.sqliteMonitor.Liveness()
	return &h
}

func (a *App) databaseStatus(context.Context) any { return a.databaseHealth() }

// storageStatus is the playback data folder's filesystem and whether cache
// cleanup trusts it (#305): GET /ether/api/status/storage, and the
// "storage" dashboard section.
func (a *App) storageStatus(context.Context) any {
	if a.playback == nil {
		return nil
	}
	if fs, ok := a.playback.PayloadFilesystem(); ok {
		return fs
	}
	return nil
}

// checkDatabase never changes the last completed observation on a failed or
// cancelled check. Reject concurrent clicks instead of queueing expensive work.
func (a *App) checkDatabase(ctx context.Context) (any, error) {
	if !a.integrityChecking.CompareAndSwap(false, true) {
		return nil, fmt.Errorf("a database integrity check is already running")
	}
	defer a.integrityChecking.Store(false)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if a.db == nil {
		return nil, fmt.Errorf("database is not available")
	}
	res, err := store.QuickCheck(ctx, a.db)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	a.recordIntegrity(res)
	return a.databaseHealth(), nil
}

// A separate heartbeat keeps outage handling independent of pool saturation
// and of cluster leadership. The SQL pools reconnect on normal use.
func (a *App) startDatabaseMonitor(ctx context.Context, rawURL string) error {
	db, err := store.OpenPostgresMonitor(rawURL)
	if err != nil {
		return err
	}
	availability := store.NewProbedAvailability()
	a.dbAvail = availability
	outage := startup.NewDatabaseOutage()
	a.dbOutage = outage
	front := a.opts.front
	if front != nil {
		front.dbOutage.Store(outage)
	}
	monitorCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan struct{})
	a.closers = append(a.closers, func() {
		stop()
		<-done
		if front != nil {
			front.dbOutage.CompareAndSwap(outage, nil)
		}
	})
	go func() {
		defer close(done)
		defer db.Close()
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		const failuresBeforeOutage = 3
		failures := 0
		for monitorCtx.Err() == nil {
			check, cancel := context.WithTimeout(monitorCtx, time.Second)
			err := db.PingContext(check)
			cancel()
			if monitorCtx.Err() != nil {
				return
			}
			if err == nil {
				failures = 0
				outage.SetReachable(true)
				availability.OK()
			} else {
				failures++
				if failures >= failuresBeforeOutage {
					outage.SetReachable(false)
					availability.Fail(err)
				}
			}
			select {
			case <-monitorCtx.Done():
				return
			case <-tick.C:
			}
		}
	}()
	return nil
}
