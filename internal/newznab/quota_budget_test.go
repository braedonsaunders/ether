package newznab

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/safefetch"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestSQLitePlaybackQueuesDurableBudgetAheadOfBackgroundWrites(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	path := filepath.Join(t.TempDir(), "ether.db")
	db, err := store.OpenPath(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	peerDB, err := store.OpenPath(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer peerDB.Close()
	cfg := testConfig("https://indexer.example")
	cfg.DailyLimit = 1
	now := time.Now()
	opts := Options{Now: func() time.Time { return now }}
	c, peer := New(cfg, db, opts), New(cfg, peerDB, opts)
	defer c.cacheWriter.close()
	defer peer.cacheWriter.close()
	play := core.WithIndexerPurpose(ctx, core.IndexerPurposePlayback)
	background := store.WithSQLiteBackgroundWriter(ctx)
	var workers sync.WaitGroup
	defer func() {
		cancel()
		workers.Wait()
		c.closeUsage(ctx)
	}()

	request := func(ctx context.Context, transport roundTripFunc) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, cfg.URL, nil)
		if err != nil {
			return err
		}
		hc := &http.Client{Transport: transport, Timeout: time.Minute}
		resp, _, err := c.budgetedDo(hc, req, "hit")
		if resp != nil {
			resp.Body.Close()
		}
		return err
	}
	blocked := errors.New("request blocked before send")
	if err := request(play, func(*http.Request) (*http.Response, error) { return nil, blocked }); !errors.Is(err, blocked) {
		t.Fatalf("unsent request: %v", err)
	}

	holder, err := db.BeginTx(background, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback()
	awaitWriter := func(stats *store.QueryStats, done <-chan error) {
		t.Helper()
		for stats.WaitTimes().WriterGate == 0 {
			select {
			case err := <-done:
				t.Fatalf("finished without waiting for a writer turn: %v", err)
			case <-ctx.Done():
				t.Fatal("writer never queued")
			case <-time.After(time.Millisecond):
			}
		}
	}

	cancelledPlay, stop := context.WithCancel(play)
	defer stop()
	cancelledPlay, cancelledStats := store.WithQueryStats(cancelledPlay)
	cancelled := make(chan error, 1)
	workers.Go(func() {
		cancelled <- request(cancelledPlay, func(*http.Request) (*http.Response, error) {
			return nil, errors.New("cancelled Play reached transport")
		})
	})
	awaitWriter(cancelledStats, cancelled)
	stop()
	if err := <-cancelled; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled Play: %v", err)
	}

	// The next chunk is already queued when Play arrives. Its transaction
	// must see Play's committed lease when it gets the writer.
	chunkCtx, chunkStats := store.WithQueryStats(background)
	chunkDone := make(chan error, 1)
	workers.Go(func() {
		chunkDone <- func() error {
			tx, err := db.BeginTx(chunkCtx, nil)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			var leases int
			if err := tx.QueryRowContext(chunkCtx, `SELECT COUNT(*) FROM newznab_budget_leases WHERE indexer_id=?`, c.indexerID()).Scan(&leases); err != nil {
				return err
			}
			if leases != 1 {
				return fmt.Errorf("next background turn saw %d leases, want 1", leases)
			}
			return nil
		}()
	})
	awaitWriter(chunkStats, chunkDone)
	play, playStats := store.WithQueryStats(play)
	playDone := make(chan error, 1)
	workers.Go(func() {
		playDone <- request(play, func(req *http.Request) (*http.Response, error) {
			// A separate handle must see the last slot held at dispatch.
			if err := peer.reserve(req.Context(), "hit"); !errors.Is(err, errBudgetLeaseHeld) {
				return nil, fmt.Errorf("peer reservation at send: got %v, want held lease", err)
			}
			return &http.Response{StatusCode: http.StatusOK, Request: req, Body: http.NoBody}, nil
		})
	})
	awaitWriter(playStats, playDone)
	if err := holder.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := <-chunkDone; err != nil {
		t.Fatal(err)
	}
	if err := <-playDone; err != nil {
		t.Fatal(err)
	}
	c.closeUsage(ctx)
	if err := peer.reserve(play, "hit"); !errors.Is(err, core.ErrBudgetExhausted) {
		t.Fatalf("peer reservation after send: %v", err)
	}
	var hits, pending, leases int
	if err := peerDB.QueryRowContext(ctx, `SELECT hits, pending_hits,
		(SELECT COUNT(*) FROM newznab_budget_leases) FROM newznab_budget WHERE indexer_id=? AND day=?`,
		c.indexerID(), c.today()).Scan(&hits, &pending, &leases); err != nil || hits != 1 || pending != 0 || leases != 0 {
		t.Fatalf("final hits=%d pending=%d leases=%d: %v", hits, pending, leases, err)
	}
}

func TestUnsentRequestReturnsItsBudgetSlot(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg := testConfig("https://indexer.example")
	cfg.DailyLimit = 1
	served := false
	c := New(cfg, db, Options{UnguardedTransportForTests: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if !served {
			return nil, safefetch.ErrBlocked
		}
		return &http.Response{StatusCode: http.StatusOK, Request: req, Body: io.NopCloser(strings.NewReader("<caps/>"))}, nil
	})})
	if _, err := c.fetchCaps(ctx); !errors.Is(err, safefetch.ErrBlocked) {
		t.Fatalf("blocked request: %v", err)
	}
	if r, err := c.Remaining(ctx); err != nil || r.HitsUsed != 0 || r.HitsRemaining != 1 {
		t.Fatalf("budget after local refusal: %+v, %v", r, err)
	}
	served = true
	if _, err := c.fetchCaps(ctx); err != nil {
		t.Fatal(err)
	}
	if r, err := c.Remaining(ctx); err != nil || r.HitsUsed != 1 || r.HitsRemaining != 0 {
		t.Fatalf("budget after a sent request: %+v, %v", r, err)
	}
}

func TestAbandonedBudgetLeaseExpiresWithoutReclaimingFreshPeer(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	clock := &fakeClock{t: time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)}
	cfg := testConfig("https://indexer.example")
	cfg.DailyLimit = 2
	opts := Options{Now: clock.now}
	abandoned := New(cfg, db, opts)
	late, err := abandoned.reserveRequest(ctx, "hit", defaultBudgetLeaseTimeout)
	if err != nil {
		t.Fatal(err)
	}
	clock.add(time.Minute)
	peer := New(cfg, db, opts)
	fresh, err := peer.reserveRequest(ctx, "hit", defaultBudgetLeaseTimeout)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := peer.Remaining(ctx); err != nil || r.HitsUsed != 0 || r.HitsRemaining != 0 {
		t.Fatalf("two in-flight slots: %+v, %v", r, err)
	}
	if err := peer.reserve(ctx, "hit"); !errors.Is(err, core.ErrIndexerHostBusy) {
		t.Fatalf("expected a temporary hold, got %v", err)
	}
	clock.add(defaultBudgetLeaseTimeout + budgetLeaseGrace - time.Minute)
	m := NewManager(db, []config.Indexer{cfg}, opts)
	defer m.Close()
	var expired int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM newznab_budget_leases WHERE expires_at<=?`, clock.now().UnixNano()).Scan(&expired); err != nil || expired != 0 {
		t.Fatalf("startup left %d expired leases: %v", expired, err)
	}
	current := m.Clients()[0]
	if r, err := current.Remaining(ctx); err != nil || r.HitsUsed != 0 || r.HitsRemaining != 1 {
		t.Fatalf("startup should recover only the expired slot: %+v, %v", r, err)
	}
	if err := current.reserve(ctx, "hit"); err != nil {
		t.Fatalf("reserve the recovered slot before midnight: %v", err)
	}
	late(true)
	fresh(true)
	if r, err := current.Remaining(ctx); err != nil || r.HitsUsed != 2 || r.HitsRemaining != 0 {
		t.Fatalf("late settlement must not consume the fresh slot: %+v, %v", r, err)
	}
}

func TestServiceUsageReconcilesAcrossClients(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg := testConfig("https://indexer.example")
	clock := &fakeClock{t: time.Date(2026, 12, 14, 23, 0, 0, 0, time.UTC)}
	opts := Options{Now: clock.now}
	c := New(cfg, db, opts)
	for i := 0; i < 8; i++ {
		if err := c.reserve(ctx, "hit"); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.reserve(ctx, "grab"); err != nil {
		t.Fatal(err)
	}
	c.noteAPILimit(ctx, []byte(`<newznab:apilimits apimax="8" grabmax="6" apicurrent="2" grabcurrent="1"/>`))
	peer := New(cfg, db, opts)
	if r, err := peer.Remaining(ctx); err != nil || r.HitsUsed != 8 || r.HitsRemaining != 6 || r.GrabsRemaining != 5 {
		t.Fatalf("first account report: %+v, %v", r, err)
	}
	if err := peer.reserve(ctx, "hit"); err != nil {
		t.Fatalf("local usage should not exhaust the service allowance: %v", err)
	}
	bg := core.WithIndexerPurpose(ctx, core.IndexerPurposeFeed)
	if err := peer.reserve(bg, "grab"); err != nil {
		t.Fatalf("an API allowance must not charge downloads: %v", err)
	}
	peer.noteAPILimit(ctx, []byte(`{"apilimits":{"@attributes":{"apicurrent":"0"}}}`))
	if r, err := c.Remaining(ctx); err != nil || r.HitsRemaining != 8 || r.GrabsRemaining != 4 {
		t.Fatalf("service reset and partial report: %+v, %v", r, err)
	}
	clock.add(time.Hour)
	if r, err := c.Remaining(ctx); err != nil || r.HitsUsed != 0 || r.HitsRemaining != 8 || r.GrabsRemaining != 6 {
		t.Fatalf("UTC day rollover: %+v, %v", r, err)
	}
}

func TestManualProbeContactsServiceWithLocalCapAndPause(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg := testConfig("https://indexer.example")
	cfg.DailyLimit = 1
	clock := &fakeClock{t: time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)}
	requests := 0
	rejected := false
	opts := Options{
		testDB: db,
		Now:    clock.now,
		UnguardedTransportForTests: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			requests++
			body := "<caps/>"
			if req.URL.Query().Get("t") == "search" {
				body = "<rss><channel/></rss>"
				if rejected {
					body = `<error code="500" description="API limit reached"/>`
				}
			}
			return &http.Response{StatusCode: http.StatusOK, Request: req, Body: io.NopCloser(strings.NewReader(body))}, nil
		}),
	}
	c := New(cfg, db, opts)
	if err := c.reserve(ctx, "hit"); err != nil {
		t.Fatal(err)
	}
	_ = c.recordRateLimit(ctx, "60", core.ErrBudgetExhausted)
	rep, err := TestDetailedWithOptions(ctx, cfg, opts)
	if err != nil || requests != 2 {
		t.Fatalf("manual check reached service %d times: %v", requests, err)
	}
	if rep.Note == nil || rep.Note.DailyCapResetAt != nextBudgetDay(clock.now()).Unix() {
		t.Fatalf("successful check should report the local cap reset: %+v", rep)
	}
	if r, err := c.Remaining(ctx); err != nil || r.HitsUsed != 3 || r.HitsRemaining != 0 {
		t.Fatalf("budget after the manual check: %+v, %v", r, err)
	}
	rejected = true
	if err := TestWithOptions(ctx, cfg, opts); err == nil || !strings.Contains(err.Error(), "daily API limit") || requests != 4 {
		t.Fatalf("service refusal after %d requests: %v", requests, err)
	}
}
