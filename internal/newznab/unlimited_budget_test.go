package newznab

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestUnlimitedDailyLimitBypassesAssumedBudget(t *testing.T) {
	db := store.OpenTest(t)
	m := NewManager(db, []config.Indexer{{
		ID:                  "unlimited-ix",
		Name:                "DrunkenSlug",
		URL:                 "https://indexer.example",
		APIKey:              "key",
		Enabled:             true,
		DailyLimit:          0,
		UnlimitedDailyLimit: true,
	}}, Options{})
	c := m.clients[0]

	// Even when the indexer reports apilimits in XML, UnlimitedDailyLimit
	// ignores the hit cap and exposes Unlimited in FeedSources, Remaining, and Usage.
	c.noteAPILimit(context.Background(), []byte(`<newznab:apilimits apimax="200" grabmax="10"/>`))
	if got := c.DailyAPILimit(); got != 0 {
		t.Fatalf("DailyAPILimit() = %d, want 0", got)
	}
	feeds := m.FeedSources()
	if len(feeds) != 1 || !feeds[0].UnlimitedDailyLimit || feeds[0].DailyFeedLimit != unlimitedDailyFeedHits || feeds[0].DailyLimit != 0 {
		t.Fatalf("FeedSources() = %+v", feeds)
	}

	// Spend past AssumedDailyLimit: what somebody asks for is never throttled by it on
	// an explicitly unlimited indexer.
	const asked = config.AssumedDailyLimit + 50
	for i := range asked {
		if err := c.reserve(core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback), "hit"); err != nil {
			t.Fatalf("playback reserve %d failed on unlimited indexer: %v", i, err)
		}
	}

	rem, err := c.Remaining(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !rem.UnlimitedDailyLimit || rem.HitsRemaining != -1 || rem.HitsLimit != 0 || rem.HitsUsed != asked {
		t.Fatalf("Remaining = %+v", rem)
	}

	usage, err := m.Usage(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(usage.Indexers) != 1 || !usage.Indexers[0].UnlimitedDailyLimit || usage.Indexers[0].DailyLimit != 0 || usage.Indexers[0].Today.Hits != int64(rem.HitsUsed) {
		t.Fatalf("Usage = %+v", usage.Indexers)
	}

	// HTTP 429 Retry-After pauses are still honoured.
	_ = c.recordRateLimit(context.Background(), "60", &APIError{Code: 429})
	if err := c.reserve(context.Background(), "hit"); !errors.Is(err, core.ErrBudgetExhausted) {
		t.Fatalf("reserve during Retry-After = %v, want ErrBudgetExhausted", err)
	}
}

// How often a feed is read goes with what its indexer allows a day.
func TestAFeedIsReadAsOftenAsItsIndexerAllows(t *testing.T) {
	for _, c := range []struct {
		name            string
		set, told, want int
		unlimited       bool
	}{
		{name: "not known", want: 48},
		{name: "a small one", set: 100, want: 48},
		{name: "1,000", set: 1000, want: 50},
		{name: "2,000", set: 2000, want: 100},
		{name: "told by the indexer", told: 2000, want: 100},
		{name: "the indexer says less than the owner", set: 10000, told: 500, want: 48},
		{name: "10,000", set: 10000, want: 150},
		{name: "Unlimited", unlimited: true, want: 500},
	} {
		m := NewManager(store.OpenTest(t), []config.Indexer{{ID: "feed", Name: "Feed", URL: "https://feed.invalid", APIKey: "k", Enabled: true, DailyLimit: c.set, UnlimitedDailyLimit: c.unlimited}}, Options{})
		client := m.clients[0]
		if c.told > 0 {
			client.noteAPILimit(t.Context(), []byte(fmt.Sprintf(`<newznab:apilimits apimax="%d"/>`, c.told)))
		}
		feeds := m.FeedSources()
		if len(feeds) != 1 || feeds[0].DailyFeedLimit != c.want {
			t.Errorf("%s: %+v, want %d pages a day", c.name, feeds, c.want)
			continue
		}
		ctx, read := core.WithUnattendedSearch(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeFeed)), 0
		for read <= c.want && client.reserve(ctx, "hit") == nil {
			read++
		}
		if limit := cmp.Or(client.DailyAPILimit(), config.AssumedDailyLimit); read != min(c.want, limit/5) && read != c.want {
			t.Errorf("%s: read %d times, want %d", c.name, read, c.want)
		}
	}
}

// backgroundWork is work of every kind that nobody waits for.
var backgroundWork = []struct {
	name string
	ctx  func(context.Context) context.Context
	most int
}{
	{"lists", func(ctx context.Context) context.Context {
		return core.WithUnattendedSearch(core.WithIndexerPurpose(ctx, core.IndexerPurposeFeed))
	}, 500},
	{"Keep", func(ctx context.Context) context.Context {
		return core.WithIndexerPurpose(core.WithKeptBackground(ctx), core.IndexerPurposeKeep)
	}, 5000},
	{"preparing what is played next", func(ctx context.Context) context.Context {
		ctx = core.WithUnattendedSearch(core.WithIndexerPurpose(ctx, core.IndexerPurposeWarmup))
		// Each title has one search.
		ctx, _ = core.WithPreparationSearch(core.WithSpeculativeGrabs(core.WithPreparationAllowance(ctx, core.NewPreparationAllowance(core.IndexerPurposeWarmup))))
		return ctx
	}, 5000},
	{"everything else", func(ctx context.Context) context.Context {
		return core.WithIndexerPurpose(ctx, core.IndexerPurposeAvailability)
	}, 1000},
}

// Work that nobody waits for has an end every day, also at an indexer with Unlimited,
// also across a restart, and says so once. Every one of 5,000 kept titles still has its
// turn, and what somebody asks for goes on.
func TestWhatNobodyWaitsForHasAnEndEveryDay(t *testing.T) {
	db := store.OpenTest(t)
	now := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	var log bytes.Buffer
	open := func() *Client {
		return NewManager(db, []config.Indexer{{ID: "open", Name: "Open", URL: "https://open.invalid", APIKey: "k", Enabled: true, UnlimitedDailyLimit: true}},
			Options{Now: func() time.Time { return now }, Logger: slog.New(slog.NewTextHandler(&log, nil))}).clients[0]
	}
	c := open()
	for day := range 2 {
		log.Reset()
		for _, work := range backgroundWork {
			made := 0
			for i := range work.most + 20 {
				if i == work.most/2 {
					c = open() // the server starts again
				}
				if err := c.reserve(work.ctx(t.Context()), "hit"); err == nil {
					made++
				} else if !errors.Is(err, core.ErrBudgetExhausted) {
					t.Fatal(err)
				}
			}
			if made != work.most {
				t.Errorf("day %d, %s: %d requests, want %d", day+1, work.name, made, work.most)
			}
		}
		if got := strings.Count(log.String(), "requests for the day"); got != len(backgroundWork) {
			t.Errorf("day %d: said %d times, want once for each kind of work: %s", day+1, got, log.String())
		}
		if got := strings.Count(log.String(), "indexer="+logredact.IndexerRef(c.indexerID())); got != len(backgroundWork) {
			t.Errorf("day %d: the indexer's reference stands in %d lines, want %d: %s", day+1, got, len(backgroundWork), log.String())
		}
		for _, purpose := range []string{core.IndexerPurposePlayback, core.IndexerPurposeDetail, core.IndexerPurposeConsole, core.IndexerPurposeRescue} {
			if err := c.reserve(core.WithIndexerPurpose(t.Context(), purpose), "hit"); err != nil {
				t.Errorf("day %d, %s: %v", day+1, purpose, err)
			}
		}
		now = now.Add(24 * time.Hour)
	}
}

// An indexer whose own limit leaves less than these numbers keeps it.
func TestAnIndexersOwnLimitStaysBelowTheEnd(t *testing.T) {
	for _, c := range []struct {
		limit                      int
		lists, keep, ahead, others int
	}{
		{limit: 200, lists: 48, keep: 100, ahead: 20, others: 160},
		{limit: 1000, lists: 50, keep: 500, ahead: 100, others: 800},
		{limit: 20000, lists: 150, keep: 5000, ahead: 2000, others: 1000},
	} {
		for i, want := range []int{c.lists, c.keep, c.ahead, c.others} {
			m := NewManager(store.OpenTest(t), []config.Indexer{{ID: "own", Name: "Own", URL: "https://own.invalid", APIKey: "k", Enabled: true, DailyLimit: c.limit}}, Options{Logger: slog.New(slog.DiscardHandler)})
			made := 0
			for made <= want && m.clients[0].reserve(backgroundWork[i].ctx(t.Context()), "hit") == nil {
				made++
			}
			if made != want {
				t.Errorf("limit %d, %s: %d requests, want %d", c.limit, backgroundWork[i].name, made, want)
			}
		}
	}
}

// The checks have used up their number, and somebody is watching an episode: the next one
// is still prepared. And the other way round, a due episode is still searched for.
func TestChecksAndPreparingAheadDontUseUpEachOther(t *testing.T) {
	ahead, checks := backgroundWork[2], backgroundWork[3]
	for _, c := range [][2]struct {
		name string
		ctx  func(context.Context) context.Context
		most int
	}{{ahead, checks}, {checks, ahead}} {
		m := NewManager(store.OpenTest(t), []config.Indexer{{ID: "open", Name: "Open", URL: "https://open.invalid", APIKey: "k", Enabled: true, UnlimitedDailyLimit: true}}, Options{Logger: slog.New(slog.DiscardHandler)})
		first, then := c[0], c[1]
		for range first.most {
			if err := m.clients[0].reserve(first.ctx(t.Context()), "hit"); err != nil {
				t.Fatal(err)
			}
		}
		if err := m.clients[0].reserve(first.ctx(t.Context()), "hit"); !errors.Is(err, core.ErrBudgetExhausted) {
			t.Fatalf("%s isn't used up: %v", first.name, err)
		}
		if err := m.clients[0].reserve(then.ctx(t.Context()), "hit"); err != nil {
			t.Errorf("%s used up %s: %v", first.name, then.name, err)
		}
	}
}
