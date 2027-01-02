package livetv

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestPassingDatabaseErrorIsNotAFileMeasurement(t *testing.T) {
	now := time.Unix(1800000000, 0)
	key := core.MovieKey(1)
	s := testService(t, Options{Now: func() time.Time { return now },
		FileLengths: func(_ context.Context, keys []core.RatingKey, _ time.Time) (map[core.RatingKey][]time.Duration, []core.RatingKey, error) {
			return nil, keys, nil
		},
		MeasureFile: func(context.Context, core.RatingKey) ([]time.Duration, error) {
			return nil, errors.New("database is locked (SQLITE_BUSY)")
		},
	})
	c := testChannel()
	c.Items = c.Items[:1]
	c.Items[0].DurationMS = (100 * time.Minute).Milliseconds()
	if _, err := s.SaveChannel(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	if err := s.collectLengths(t.Context()); err != nil {
		t.Fatal(err)
	}
	facts, err := s.titleFacts(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if got := facts[key].rests; got.After(now.Add(time.Hour)) {
		t.Fatalf("file never examined, stored delay %v", got.Sub(now))
	}
}

func TestInterruptedTitleChecksYieldAndRetry(t *testing.T) {
	ctx := t.Context()
	clock := &testClock{now: time.Unix(1800000000, 0)}
	var tried []core.RatingKey
	s := testService(t, Options{Now: clock.Now, Settled: make(chan struct{}),
		FileLengths: func(_ context.Context, keys []core.RatingKey, since time.Time) (map[core.RatingKey][]time.Duration, []core.RatingKey, error) {
			if !since.IsZero() {
				return nil, nil, nil
			}
			return nil, keys, nil
		},
		MeasureFile: func(_ context.Context, key core.RatingKey) ([]time.Duration, error) {
			tried = append(tried, key)
			if len(tried) <= mostUnmeasured {
				return nil, context.DeadlineExceeded
			}
			return []time.Duration{100 * time.Minute}, nil
		},
	})
	c := testChannel()
	c.Items = nil
	for i := range mostUnmeasured + 1 {
		c.Items = append(c.Items, Item{Key: core.MovieKey(int64(i + 1)), Title: "Film", DurationMS: (100 * time.Minute).Milliseconds()})
	}
	if _, err := s.SaveChannel(ctx, c); err != nil {
		t.Fatal(err)
	}
	// A previous version stored this week-long rest even for a failed lookup.
	if _, err := s.o.DB.ExecContext(ctx, "INSERT INTO livetv_title_lengths(channel_id,title_key,from_ms,length_ms,note) VALUES('',?,?,?,'2')",
		int64(c.Items[0].Key), factRests, clock.Now().Add(7*24*time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.collectLengths(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if len(tried) != mostUnmeasured || tried[0] != c.Items[0].Key {
		t.Fatalf("first batch %v, want first three including legacy rest", tried)
	}
	clock.Set(clock.Now().Add(lengthsEvery))
	if err := s.collectLengths(ctx); err != nil {
		t.Fatal(err)
	}
	facts, err := s.titleFacts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(tried) != mostUnmeasured+len(c.Items) || tried[mostUnmeasured] != c.Items[mostUnmeasured].Key {
		t.Fatalf("next batch must start with the waiting title and retry the others: %v", tried)
	}
	for _, item := range c.Items {
		if f := facts[item.Key]; f.length != 100*time.Minute || f.failed != 0 {
			t.Fatalf("title %v after recovery: %+v", item.Key, f)
		}
	}
}

func TestTwoSlowTitlesBackOffInMemory(t *testing.T) {
	start := time.Unix(1800000000, 0)
	clock := &testClock{now: start}
	tried := map[core.RatingKey][]int{}
	s := testService(t, Options{Now: clock.Now, Settled: make(chan struct{}),
		FileLengths: func(_ context.Context, keys []core.RatingKey, _ time.Time) (map[core.RatingKey][]time.Duration, []core.RatingKey, error) {
			return nil, keys, nil
		},
		MeasureFile: func(_ context.Context, key core.RatingKey) ([]time.Duration, error) {
			tried[key] = append(tried[key], int(clock.Now().Sub(start)/time.Hour))
			return nil, context.DeadlineExceeded
		},
	})
	c := testChannel()
	if _, err := s.SaveChannel(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	for hour := range 72 {
		clock.Set(start.Add(time.Duration(hour) * time.Hour))
		for range 2 { // an extra wake must not defeat the pause
			if err := s.collectLengths(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, item := range c.Items {
		if got := tried[item.Key]; !slices.Equal(got, []int{0, 1, 3, 7, 15, 31, 55}) {
			t.Fatalf("title %v tried %d times at hours %v", item.Key, len(got), got)
		}
	}
	if facts, err := s.titleFacts(t.Context()); err != nil || len(facts) != 0 {
		t.Fatalf("unexpected persistent facts %v, %v", facts, err)
	}
}
