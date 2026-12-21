package playback

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Keep the resolved payload under an existing owner while tracing admission.
// A first-ever NZB open also publishes its payload capabilities, an independent
// transaction which must remain visible in a full request trace.
func holdDecisionPayload(t *testing.T, h *harness) {
	t.Helper()
	p := h.m.resume.payload
	o, err := p.reserve(t.Context(), owner.ID, "plex", "fixture", "other-source", nzbHash([]byte("nzb-A")), "source-open")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := p.release(context.Background(), o); err != nil {
			t.Error(err)
		}
	})
}

func TestPlexDecisionPreparationWritesOnlyForNewEnforcedAdmission(t *testing.T) {
	for _, limit := range []int{0, 1} {
		name := "limits disabled"
		if limit > 0 {
			name = "limits enforced"
		}
		t.Run(name, func(t *testing.T) {
			open := make(chan struct{})
			a, b, _ := twoNodes(t, func(h *harness, o *Options) {
				h.cfg.Server.MaxStreams = limit
				h.cfg.Server.DefaultStreamLimit = limit
				o.SessionHeartbeat = time.Hour
				o.PrepareTimeout = 20 * time.Second
				h.testEngine = &heldDecisionSourceEngine{Engine: h.engine, open: open}
			})
			holdDecisionPayload(t, a)
			caps := defaultCaps("plex-tv")
			caps.Protocol = "plex"
			ctx, cancel := context.WithTimeout(core.WithExplicitPlay(t.Context()), 15*time.Second)
			defer cancel()
			checkBudget := func(trace *store.QueryStats, wantWrites int64) {
				t.Helper()
				if got := trace.Writes(); got != wantWrites {
					t.Fatalf("preparation writes = %d, want %d; statements: %+v", got, wantWrites, trace.Statements())
				}
				if got := trace.WriteTransactions(); got != wantWrites {
					t.Fatalf("preparation write transactions = %d, want %d", got, wantWrites)
				}
			}
			waitForSnapshot := func(id, kind string, updated int64) {
				t.Helper()
				eventually(t, "registry publishes "+kind+" "+id, func() bool {
					var found bool
					return a.db.QueryRowContext(ctx, `SELECT EXISTS (
						SELECT 1 FROM playback_live_sessions WHERE id=? AND node_id=? AND kind=? AND updated_at=?
					)`, id, a.m.reg.self, kind, updated).Scan(&found) == nil && found
				})
			}

			request, freshTrace := store.WithQueryStats(ctx)
			type result struct {
				session *core.PlaySession
				err     error
			}
			done := make(chan result, 1)
			go func() {
				// This is the source preparation API called by universal decision GET.
				ps, err := a.m.PrepareWithin(request, 0, owner, movieKey, caps, "", false)
				done <- result{session: ps, err: err}
			}()
			// Force the reservation wake to finish while preparation is still
			// blocked on the source. A fast worker must obey the same budget.
			id := a.m.prepareIdentity(owner.ID, movieKey, caps, "", false, true)
			waitForSnapshot(pendingID(a.m.reg.self, id), unitPending, a.clock.Now().UnixMilli())
			close(open)
			first := <-done
			if first.err != nil {
				t.Fatal(first.err)
			}
			fresh := first.session
			waitForSnapshot(fresh.ID, unitSession, a.clock.Now().UnixMilli())
			checkBudget(freshTrace, int64(limit))

			// A distinct timestamp confirms the repeat's own refresh committed
			// before reading its write budget.
			a.clock.Advance(time.Millisecond)
			repeat, repeatTrace := store.WithQueryStats(ctx)
			reused, err := a.m.PrepareWithin(repeat, 0, owner, movieKey, caps, "", false)
			if err != nil {
				t.Fatal(err)
			}
			if reused.ID != fresh.ID || !reused.PreparedOnly {
				t.Fatalf("repeat decision did not reuse the prepared source: first=%s second=%s prepared=%t", fresh.ID, reused.ID, reused.PreparedOnly)
			}
			waitForSnapshot(reused.ID, unitSession, a.clock.Now().UnixMilli())
			checkBudget(repeatTrace, 0)

			eventually(t, "peer sees the prepared session", func() bool {
				for _, remote := range b.m.RemoteSessions(ctx) {
					if remote.ID == fresh.ID {
						return remote.PreparedOnly
					}
				}
				return false
			})
		})
	}
}

type heldDecisionSourceEngine struct {
	core.Engine
	open <-chan struct{}
}

func (e *heldDecisionSourceEngine) Open(ctx context.Context, id string, nzb []byte) (core.MediaSource, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-e.open:
		return e.Engine.Open(ctx, id, nzb)
	}
}

func TestPlexDecisionPreparationReservesOneClusterSlotAtomically(t *testing.T) {
	open := make(chan struct{})
	a, b, _ := twoNodes(t, func(h *harness, o *Options) {
		h.cfg.Server.MaxStreams = 1
		o.PrepareTimeout = 10 * time.Second
		// Exercise the two request transactions without a concurrent
		// periodic status refresh. Session-change kicks still run.
		o.SessionHeartbeat = time.Hour
		h.testEngine = &heldDecisionSourceEngine{Engine: h.engine, open: open}
	})
	holdDecisionPayload(t, a)
	holdDecisionPayload(t, b)
	type result struct {
		manager *Manager
		session *core.PlaySession
		err     error
		trace   *store.QueryStats
	}
	begin := make(chan struct{})
	results := make(chan result, 2)
	ctx, cancel := context.WithTimeout(core.WithExplicitPlay(t.Context()), 8*time.Second)
	defer cancel()
	for i, m := range []*Manager{a.m, b.m} {
		caps := defaultCaps([]string{"plex-tv", "plex-phone"}[i])
		caps.Protocol = "plex"
		go func() {
			req, trace := store.WithQueryStats(ctx)
			<-begin
			ps, err := m.PrepareWithin(req, 0, owner, movieKey, caps, "", false)
			results <- result{m, ps, err, trace}
		}()
	}
	close(begin)

	denied := <-results
	if !errors.Is(denied.err, core.ErrStreamLimit) || denied.session != nil || denied.trace.Writes() != 0 {
		t.Fatalf("competing decision = %v, %v, writes=%d, want stream-limit denial without mutation",
			denied.session, denied.err, denied.trace.Writes())
	}
	var pending int
	if err := a.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM playback_live_sessions WHERE kind=?", unitPending).Scan(&pending); err != nil || pending != 1 {
		t.Fatalf("pending stream claims = %d, %v, want 1", pending, err)
	}

	close(open)
	winner := <-results
	if winner.err != nil || winner.session == nil || winner.trace.Writes() != 1 || winner.trace.WriteTransactions() != 1 {
		t.Fatalf("winning decision = %v, %v, writes=%d, transactions=%d",
			winner.session, winner.err, winner.trace.Writes(), winner.trace.WriteTransactions())
	}
	var claimWrites int64
	for _, stmt := range winner.trace.Statements() {
		if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(stmt.SQL)), "INSERT INTO PLAYBACK_LIVE_SESSIONS(") {
			claimWrites += stmt.Count
		}
	}
	if claimWrites != 1 {
		t.Fatalf("request did not make exactly one stream claim: %+v", winner.trace.Statements())
	}
	eventually(t, "pending claim becomes the prepared session", func() bool {
		var count int
		var kind string
		return a.db.QueryRowContext(t.Context(), "SELECT COUNT(*), COALESCE(MIN(kind), '') FROM playback_live_sessions").
			Scan(&count, &kind) == nil && count == 1 && kind == unitSession
	})
	winner.manager.Stop(winner.session.ID)
	eventually(t, "prepared session releases its cluster claim", func() bool {
		var remaining int
		return a.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM playback_live_sessions").Scan(&remaining) == nil && remaining == 0
	})
	caps := defaultCaps("plex-retry")
	caps.Protocol = "plex"
	if _, err := denied.manager.PrepareWithin(ctx, 0, owner, movieKey, caps, "", false); err != nil {
		t.Fatalf("previously denied node could not play after cleanup: %v", err)
	}
}
