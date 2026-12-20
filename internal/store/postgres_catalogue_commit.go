package store

import (
	"context"
	"database/sql"
	"sync"
	"sync/atomic"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var postgresCatalogueCommitObservers sync.Map // primary *sql.DB -> *postgresCatalogueCommitObserver

type markerCommitCallbacks struct {
	catalogue func()
	policy    func()
}

type postgresCatalogueCommitObserver struct {
	onCommit atomic.Pointer[markerCommitCallbacks]
}

// FollowPostgresMarkerCommits wakes each fold whose marker was queued by a
// successful local commit. Callbacks must not block or use the writer connection.
func FollowPostgresMarkerCommits(db *sql.DB, catalogue, policy func()) func() {
	observer, ok := postgresCatalogueCommitObservers.Load(db)
	if !ok {
		return func() {}
	}
	o := observer.(*postgresCatalogueCommitObserver)
	callbacks := &markerCommitCallbacks{catalogue: catalogue, policy: policy}
	o.onCommit.Store(callbacks)
	return func() { o.onCommit.CompareAndSwap(callbacks, nil) }
}

func (o *postgresCatalogueCommitObserver) configure(_ context.Context, cfg *pgx.ConnConfig) error {
	t := &postgresCatalogueCommitTrace{observer: o}
	cfg.Tracer = t
	cfg.OnNotice = func(_ *pgconn.PgConn, n *pgconn.Notice) {
		if n.Code != "ET042" {
			return
		}
		switch n.Message {
		case "Ether catalogue commit pending":
			t.cataloguePending = true
		case "Ether viewer policy commit pending":
			t.policyPending = true
		}
	}
	return nil
}

type postgresCatalogueCommitTrace struct {
	observer         *postgresCatalogueCommitObserver
	cataloguePending bool // used only by this pgx connection
	policyPending    bool
}

func (t *postgresCatalogueCommitTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}

func (t *postgresCatalogueCommitTrace) TraceQueryEnd(_ context.Context, conn *pgx.Conn, data pgx.TraceQueryEndData) {
	// pgx has read ReadyForQuery here, including when an autocommit
	// statement returns rows. A notice inside an open transaction only
	// arms the callback. Rollback discards its marker.
	if conn.PgConn().TxStatus() != 'I' || (!t.cataloguePending && !t.policyPending) {
		return
	}
	catalogue, policy := t.cataloguePending, t.policyPending
	t.cataloguePending, t.policyPending = false, false
	if data.Err != nil || data.CommandTag.String() == "ROLLBACK" {
		return
	}
	if callbacks := t.observer.onCommit.Load(); callbacks != nil {
		if catalogue {
			callbacks.catalogue()
		}
		if policy {
			callbacks.policy()
		}
	}
}
