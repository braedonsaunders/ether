package catalog

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestSashSeasonsCacheReadsOnlyMissingShows(t *testing.T) {
	cache := newSashSeasonCache()
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	one, two, three := core.ShowKey(1), core.ShowKey(2), core.ShowKey(3)
	var calls [][]core.RatingKey
	unavailable := errors.New("read unavailable")
	load := func(_ context.Context, keys []core.RatingKey, _ time.Time) (map[core.RatingKey][]core.SashSeason, error) {
		calls = append(calls, slices.Clone(keys))
		if slices.Contains(keys, three) && len(calls) == 3 {
			return nil, unavailable
		}
		return map[core.RatingKey][]core.SashSeason{one: {{Number: 1}}}, nil
	}
	for _, tc := range []struct {
		age   time.Duration
		shows []core.RatingKey
		query []core.RatingKey
		err   error
	}{
		{0, []core.RatingKey{one, two}, []core.RatingKey{one, two}, nil},
		{time.Minute, []core.RatingKey{one, two}, nil, nil},
		{sashSeasonTTL, []core.RatingKey{one}, []core.RatingKey{one}, nil},
		{sashSeasonTTL, []core.RatingKey{one, three}, []core.RatingKey{three}, unavailable},
		{sashSeasonTTL, []core.RatingKey{one, three}, []core.RatingKey{three}, nil},
	} {
		before := len(calls)
		got, err := cache.read(t.Context(), tc.shows, now.Add(tc.age), load)
		if !errors.Is(err, tc.err) || len(got[one]) != 1 || got[two] != nil {
			t.Fatalf("age %v: schedules %v, error %v", tc.age, got, err)
		}
		if tc.query == nil {
			if len(calls) != before {
				t.Fatalf("age %v: read %v from a warm cache", tc.age, calls[before:])
			}
		} else if len(calls) != before+1 || !slices.Equal(calls[before], tc.query) {
			t.Fatalf("age %v: read %v, want only %v", tc.age, calls[before:], tc.query)
		}
	}
}

type sashWaitContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *sashWaitContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func TestSashSeasonsSharedReadSurvivesFirstAskerLeaving(t *testing.T) {
	cache := newSashSeasonCache()
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	shows := []core.RatingKey{core.ShowKey(1)}
	var reads atomic.Int32
	started, resume := make(chan struct{}), make(chan struct{})
	load := func(ctx context.Context, _ []core.RatingKey, _ time.Time) (map[core.RatingKey][]core.SashSeason, error) {
		if reads.Add(1) == 1 {
			close(started)
		}
		select {
		case <-resume:
			return map[core.RatingKey][]core.SashSeason{shows[0]: {{Number: 1}}}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	first, cancel := context.WithCancel(t.Context())
	firstDone := make(chan error, 1)
	go func() {
		_, err := cache.read(first, shows, now, load)
		firstDone <- err
	}()
	<-started
	cancel()
	if err := <-firstDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("first asker error = %v", err)
	}
	waiter := &sashWaitContext{Context: t.Context(), waiting: make(chan struct{})}
	secondDone := make(chan error, 1)
	go func() {
		got, err := cache.read(waiter, shows, now, load)
		if err == nil && len(got[shows[0]]) != 1 {
			err = errors.New("second asker did not receive the season")
		}
		secondDone <- err
	}()
	<-waiter.waiting
	close(resume)
	if err := <-secondDone; err != nil || reads.Load() != 1 {
		t.Fatalf("shared read: %d loads, second asker error %v", reads.Load(), err)
	}
}

func TestSashSeasonsClearsPanickedRead(t *testing.T) {
	cache := newSashSeasonCache()
	shows := []core.RatingKey{core.ShowKey(1)}
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	_, err := cache.read(t.Context(), shows, now, func(context.Context, []core.RatingKey, time.Time) (map[core.RatingKey][]core.SashSeason, error) {
		panic("fixture load panic")
	})
	if err == nil {
		t.Fatal("panicked read should report an error")
	}
	got, err := cache.read(t.Context(), shows, now, func(context.Context, []core.RatingKey, time.Time) (map[core.RatingKey][]core.SashSeason, error) {
		return map[core.RatingKey][]core.SashSeason{shows[0]: {{Number: 1}}}, nil
	})
	if err != nil || len(got[shows[0]]) != 1 {
		t.Fatalf("retried schedule = %v, error %v", got, err)
	}
}

func TestSashSeasonsCountsPackedEpisodesInAlternateOrder(t *testing.T) {
	db := store.OpenTest(t)
	c := &Catalog{db: db}
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	show := core.ShowKey(1)
	alternate, _ := core.AllocatedKey(core.KindEpisode, 1)
	_, err := db.ExecContext(t.Context(), `INSERT INTO catalog_titles(key,type,show_key,season,episode,released_ts)
		VALUES (?,?,?,?,?,?), (?,?,?,?,?,?)`, core.EpisodeKey(1, 1, 1), "episode", show, 1, 1, now.Unix(),
		alternate, "episode", show, 1, 1, now.AddDate(0, 0, 1).Unix())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), "INSERT INTO catalog_episode_order(show_key,provider,order_kind) VALUES(?,'tvdb','dvd')", show); err != nil {
		t.Fatal(err)
	}
	got, err := c.SashSeasons(t.Context(), []core.RatingKey{show}, now)
	if seasons := got[show]; err != nil || len(seasons) != 1 || seasons[0].Episodes != 1 || seasons[0].Aired != 1 || !seasons[0].Next.IsZero() {
		t.Fatalf("schedule = %+v, error %v", got, err)
	}
}

// BenchmarkSashSeasonsLongShow reads one show with 10,000 episodes in 40 seasons, as a
// single picture of it does.
func BenchmarkSashSeasonsLongShow(b *testing.B) {
	db := store.OpenTest(b)
	c := &Catalog{db: db}
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	if _, err := db.ExecContext(b.Context(), `WITH RECURSIVE episodes(n) AS (
		SELECT 0 UNION ALL SELECT n+1 FROM episodes WHERE n<9999
	)
	INSERT INTO catalog_titles(key,type,show_key,season,episode,released_ts,child_count)
	SELECT CAST(? AS BIGINT)+(n/250+1)*10000+n%250+1,'episode',CAST(? AS BIGINT),n/250+1,n%250+1,CAST(? AS BIGINT),0 FROM episodes`,
		core.EpisodeKey(1, 0, 0), core.ShowKey(1), now.Unix()); err != nil {
		b.Fatal(err)
	}
	if _, err := db.ExecContext(b.Context(), "ANALYZE"); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		got, err := c.SashSeasons(b.Context(), []core.RatingKey{core.ShowKey(1)}, now)
		if err != nil || len(got[core.ShowKey(1)]) != 40 || got[core.ShowKey(1)][0].Aired != 250 {
			b.Fatalf("%d seasons, %v", len(got[core.ShowKey(1)]), err)
		}
	}
}

func BenchmarkSashSeasonsPage(b *testing.B) {
	db := store.OpenTest(b)
	c := &Catalog{db: db}
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	if _, err := db.ExecContext(b.Context(), `WITH RECURSIVE shows(s) AS (SELECT 1 UNION ALL SELECT s+1 FROM shows WHERE s<60),
		episodes(n) AS (SELECT 0 UNION ALL SELECT n+1 FROM episodes WHERE n<199)
	INSERT INTO catalog_titles(key,type,show_key,season,episode,released_ts,child_count)
	SELECT CAST(? AS BIGINT)+CAST(s AS BIGINT)*10000000+(n/20+1)*10000+n%20+1,'episode',CAST(? AS BIGINT)+s,n/20+1,n%20+1,CAST(? AS BIGINT),0 FROM shows CROSS JOIN episodes`,
		core.EpisodeKey(0, 0, 0), core.ShowKey(0), now.Unix()); err != nil {
		b.Fatal(err)
	}
	if _, err := db.ExecContext(b.Context(), "ANALYZE"); err != nil {
		b.Fatal(err)
	}
	page := make([]core.RatingKey, 60)
	for i := range page {
		page[i] = core.ShowKey(int64(i + 1))
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if got, err := c.SashSeasons(b.Context(), page, now); err != nil || len(got) != 60 || len(got[page[0]]) != 10 {
			b.Fatalf("%d shows, %v", len(got), err)
		}
	}
}
