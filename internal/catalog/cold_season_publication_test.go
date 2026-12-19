package catalog

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

type gatedSeasonProvider struct {
	TMDB
	started, release chan struct{}
	calls            atomic.Int64
	err              error
}

func (p *gatedSeasonProvider) SeasonDetails(ctx context.Context, _ int64, season int) (*tmdb.SeasonDetails, error) {
	p.calls.Add(1)
	if season != 1 {
		return nil, core.ErrNotFound
	}
	select {
	case p.started <- struct{}{}:
	default:
	}
	select {
	case <-p.release:
		return nil, p.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestColdSeasonDiscoverySharesFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"provider failure", errors.New("provider unavailable")},
		{"publication deadline", context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			p := &gatedSeasonProvider{started: make(chan struct{}, 1), release: make(chan struct{}), err: tc.err}
			c, err := New(store.OpenTest(t), p, config.Catalog{}, nil, WithNow(func() time.Time { return now }))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(c.Close)
			release := sync.OnceFunc(func() { close(p.release) })
			t.Cleanup(release)

			const showID = 7331
			show := core.ShowKey(showID)
			ctx := t.Context()
			if err := c.UpsertDetailedTitle(ctx, core.Title{Key: show, Type: core.TypeShow,
				IDs: core.IDs{TMDB: showID}, Title: "Show", Released: now.AddDate(0, -1, 0),
			}); err != nil {
				t.Fatal(err)
			}
			seasons := []core.Title{
				{Key: core.SeasonKey(showID, 1), Type: core.TypeSeason, ShowKey: show, Season: 1, Title: "Season 1", Released: now.AddDate(0, -1, 0), ChildCount: 1},
				{Key: core.SeasonKey(showID, 2), Type: core.TypeSeason, ShowKey: show, Season: 2, Title: "Season 2", Released: now.AddDate(0, 1, 0), ChildCount: 1},
			}
			for _, season := range seasons {
				if err := c.UpsertTitle(ctx, season, false); err != nil {
					t.Fatal(err)
				}
			}
			if started, err := c.loadSeasonsLater(ctx, showID, nil); !started || err != nil {
				t.Fatalf("discovery admission = %v, %v", started, err)
			}
			<-p.started

			joined := make(chan struct{}, 2)
			results := make(chan error, 2)
			viewer := core.WithCompleteEpisodeList(ctx, show)
			viewer = core.WithColdPublicationWait(viewer, 3*time.Minute)
			viewer = core.WithPublicationWaitScope(viewer, func(wait func() error) error {
				joined <- struct{}{}
				return wait()
			})
			for range 2 {
				go func() {
					_, err := c.loadSeasons(viewer, showID, seasons[:1])
					results <- err
				}()
			}
			for range 2 {
				select {
				case <-joined:
				case err := <-results:
					t.Fatalf("reader returned before joining discovery: %v", err)
				}
			}
			release()
			for range 2 {
				if err := <-results; !errors.Is(err, tc.err) {
					t.Errorf("joined discovery = %v, want %v", err, tc.err)
				}
			}
			if started, err := c.loadSeasonsLater(ctx, showID, nil); started || !errors.Is(err, tc.err) {
				t.Errorf("discovery cooldown = %v, %v, want completed failure", started, err)
			}
			if _, err := c.loadSeasons(viewer, showID, seasons[:1]); !errors.Is(err, tc.err) {
				t.Errorf("cold open during cooldown = %v, want %v", err, tc.err)
			}
			if calls := p.calls.Load(); calls != 1 {
				t.Errorf("provider calls = %d, want one and no future-season call", calls)
			}
		})
	}
}

type countedColdOrderSource struct {
	layoutSource
	calls int
}

func (s *countedColdOrderSource) Seasons(ctx context.Context, ref core.ProviderRef, order core.EpisodeOrder) ([]core.SeasonSummary, error) {
	s.calls++
	return s.layoutSource.Seasons(ctx, ref, order)
}

func (s *countedColdOrderSource) Episodes(ctx context.Context, ref core.ProviderRef, order core.EpisodeOrder, season int) ([]core.EpisodeDetail, error) {
	s.calls++
	return s.layoutSource.Episodes(ctx, ref, order, season)
}

func TestColdOrderedShowBrowseReadsOnlyPublishedHeadersAndLeaves(t *testing.T) {
	ctx := t.Context()
	c, err := New(store.OpenTest(t), nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	source := &countedColdOrderSource{}
	c.MetadataSources().Register(source)
	order := core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderAired}
	c.SetEpisodeOrderDefault(func(context.Context, *core.Title) (EffectiveEpisodeOrder, error) {
		return EffectiveEpisodeOrder{LibraryDefault: order, LibraryID: 1}, nil
	})
	show := core.ShowKey(73)
	if err := c.UpsertDetailedTitle(ctx, core.Title{Key: show, Type: core.TypeShow,
		IDs: core.IDs{TMDB: 73, TVDB: 300}, Title: "Show", Released: metadataDate("2024-01-01"),
	}); err != nil {
		t.Fatal(err)
	}
	if items, err := c.Children(WithPublishedMetadata(ctx), show); err != nil || len(items) != 0 || source.calls != 0 {
		t.Fatalf("unpublished order = %+v, %v; provider calls %d", items, err, source.calls)
	}
	if err := c.RefreshEpisodeOrder(ctx, show); err != nil {
		t.Fatal(err)
	}
	calls := source.calls
	read, pending := core.WithDetailPending(WithPublishedMetadata(ctx), show)
	items, err := c.Children(read, show)
	if err != nil || len(items) != 1 || !items[0].SeasonSummaryOnly {
		t.Fatalf("published order manifest = %+v, %v", items, err)
	}
	if fields := pending.Fields(); len(fields) != 0 {
		t.Errorf("published headers reported pending fields %v", fields)
	}
	if items, err := c.Grandchildren(read, show); err != nil || len(items) != 0 || source.calls != calls {
		t.Errorf("unpublished episodes = %+v, %v; provider calls %d, want %d", items, err, source.calls, calls)
	}
	if fields := pending.Fields(); len(fields) != 1 || fields[0] != "episodes" {
		t.Errorf("pending fields = %v, want only episodes", fields)
	}
}

type gatedShowProvider struct {
	TMDB
	started, release chan struct{}
	err              error
}

func (p *gatedShowProvider) TVDetails(ctx context.Context, _ int64) (*tmdb.TVDetails, error) {
	p.started <- struct{}{}
	select {
	case <-p.release:
		return nil, p.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestColdSeasonOpenSharesSlowParentHydration(t *testing.T) {
	providerErr := errors.New("provider unavailable")
	p := &gatedShowProvider{started: make(chan struct{}, 1), release: make(chan struct{}), err: providerErr}
	c, err := New(store.OpenTest(t), p, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	release := sync.OnceFunc(func() { close(p.release) })
	t.Cleanup(release)
	ctx := t.Context()

	if _, err := c.getShow(WithReadWaitBudget(ctx, 0), 7331); !errors.Is(err, core.ErrNotAvailable) || errors.Is(err, core.ErrNotFound) {
		t.Fatalf("show read during hydration = %v, want unavailable", err)
	}
	<-p.started

	season := core.SeasonKey(7331, 1)
	cold := core.WithColdDetail(core.WithColdPublicationWait(ctx, 0), season)
	if _, err := c.Get(cold, season); !errors.Is(err, core.ErrDetailPending) || errors.Is(err, core.ErrNotFound) {
		t.Errorf("season read during parent hydration = %v, want pending", err)
	}

	release()
	c.WaitRefreshes()
	if _, err := c.Get(cold, season); !errors.Is(err, providerErr) || !errors.Is(err, core.ErrNotAvailable) || errors.Is(err, core.ErrNotFound) {
		t.Errorf("season read after parent failure = %v, want provider failure as unavailable", err)
	}
}
