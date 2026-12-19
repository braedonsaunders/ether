package catalog

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/viewerpolicy"
)

// catalogueWriteGeneration is the stamp shared by local and distributed
// catalogue caches. Reading it never changes the stamp.
type catalogueWriteGeneration struct {
	atomic.Uint64
	connected  atomic.Pointer[func() bool]
	revisionMu sync.Mutex
	revision   int64
}

func (g *catalogueWriteGeneration) following() bool {
	connected := g.connected.Load()
	return connected != nil && (*connected)()
}

// FollowCatalogueChanges starts post-commit folding on every PostgreSQL
// node. A shared listener also invalidates caches after writes and reconnects.
// Standalone nodes pass a nil bus.
func (c *Catalog) FollowCatalogueChanges(bus clusterbus.Bus, connected func() bool) func() {
	catalogueWake := make(chan struct{}, 1)
	policyWake := make(chan struct{}, 1)
	done := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	queueFold := func(wake chan<- struct{}) {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
	stopLocal := store.FollowPostgresMarkerCommits(c.db,
		func() { queueFold(catalogueWake) },
		func() { queueFold(policyWake) },
	)
	var unsubscribers []func()
	if bus != nil {
		invalidate := func([]byte) { c.writeGen.Add(1) }
		committed := func(payload []byte) {
			invalidate(payload)
			queueFold(catalogueWake)
		}
		// Another node queued order publication, or a reconnect may have
		// missed that it did: read the next due time again.
		orders := func([]byte) { c.WakeOrderPublication() }
		unsubscribers = append(unsubscribers,
			bus.Subscribe("catalog-tallies", committed),
			bus.Subscribe(clusterbus.TopicResync, invalidate),
			bus.Subscribe(clusterbus.TopicDisconnected, invalidate),
			bus.Subscribe(orderJobsTopic, orders),
			bus.Subscribe(clusterbus.TopicResync, orders),
		)
		c.writeGen.Add(1)
		c.writeGen.connected.Store(&connected)
	}
	if c.db != nil && store.DialectOf(c.db) == store.Postgres {
		go c.foldCommitMarkers(ctx, catalogueWake, policyWake, done)
	} else {
		close(done)
	}
	return func() {
		stopLocal()
		for _, unsubscribe := range unsubscribers {
			unsubscribe()
		}
		c.writeGen.connected.Store(nil)
		cancel()
		<-done
	}
}

// PrepareCatalogueRequest reads the shared commit revision before a request
// can consult local catalogue caches, only when the listener is disconnected.
func (c *Catalog) PrepareCatalogueRequest(ctx context.Context) (context.Context, error) {
	if c.writeGen.connected.Load() == nil || c.writeGen.following() {
		return ctx, nil
	}
	if !reqmemo.Active(ctx) {
		ctx = reqmemo.With(ctx)
	}
	err := c.writeGen.refreshRevision(ctx, func() (int64, error) {
		var revision int64
		err := c.db.QueryRowContext(ctx, catalogueCommitRevisionSQL).Scan(&revision)
		return revision, err
	})
	return ctx, err
}

func (g *catalogueWriteGeneration) refreshRevision(ctx context.Context, read func() (int64, error)) error {
	_, err := reqmemo.Snapshot(reqmemo.WithPageSnapshot(ctx), "catalogue-commit-revision", func() (int64, error) {
		revision, err := read()
		if err != nil {
			return 0, err
		}
		g.revisionMu.Lock()
		defer g.revisionMu.Unlock()
		// Concurrent requests may finish their reads in reverse order.
		if revision > g.revision {
			g.Add(1)
			g.revision = revision
		}
		return revision, nil
	})
	return err
}

// The counter and pending markers are read in one MVCC snapshot. Moving
// markers into the counter does not change the observed revision, and
// readers see committed writes even if every listener is disconnected.
const catalogueCommitRevisionSQL = `SELECT revision + (SELECT COUNT(*) FROM catalog_commit_pending)
	FROM catalog_commit_revision WHERE id=1`

const foldCatalogueCommitSQL = `
WITH claimed AS (
	SELECT xid FROM catalog_commit_pending ORDER BY xid LIMIT ? FOR UPDATE SKIP LOCKED
), drained AS (
	DELETE FROM catalog_commit_pending p USING claimed c WHERE p.xid=c.xid RETURNING p.xid
), batch AS (
	SELECT COUNT(*) AS n FROM drained
), bumped AS (
	UPDATE catalog_commit_revision SET revision=revision+batch.n
	FROM batch WHERE id=1 AND batch.n>0 RETURNING batch.n
)
SELECT COALESCE((SELECT n FROM bumped),0)`

// foldCommitMarkers catches up committed markers at startup, then runs each
// fold only on its matching commit signal.
func (c *Catalog) foldCommitMarkers(ctx context.Context, catalogueWake, policyWake <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	const batchLimit = 512
	db := store.BackgroundDB(c.db)
	fold := func(message string, batch func() (int, error)) {
		for ctx.Err() == nil {
			count, err := batch()
			if err != nil && ctx.Err() == nil {
				c.log.Warn(message, "err", err)
			}
			if err != nil || count < batchLimit {
				return
			}
		}
	}
	foldCatalogue := func() {
		fold("catalog: fold commit revisions", func() (int, error) {
			var count int
			err := db.QueryRowContext(ctx, foldCatalogueCommitSQL, batchLimit).Scan(&count)
			return count, err
		})
	}
	foldPolicy := func() {
		fold("catalog: fold viewer policy commits", func() (int, error) {
			return viewerpolicy.FoldPendingCommits(ctx, db, batchLimit)
		})
	}

	var cataloguePending, policyPending bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM catalog_commit_pending),
		EXISTS (SELECT 1 FROM viewer_policy_pending)`).Scan(&cataloguePending, &policyPending)
	if err != nil && ctx.Err() == nil {
		c.log.Warn("catalog: check pending commit markers", "err", err)
	}
	if cataloguePending {
		foldCatalogue()
	}
	if policyPending {
		foldPolicy()
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-catalogueWake:
			foldCatalogue()
		case <-policyWake:
			foldPolicy()
		}
	}
}
