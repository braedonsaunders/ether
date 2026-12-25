package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/tmdb"
)

type changesPageFunc func(time.Time, time.Time, int) (*tmdb.Paged[tmdb.ChangedID], error)

func (f changesPageFunc) Changes(_ context.Context, _ bool, start, end time.Time, page int) (*tmdb.Paged[tmdb.ChangedID], error) {
	return f(start, end, page)
}

func changesPage(page, total int, id int64) *tmdb.Paged[tmdb.ChangedID] {
	return &tmdb.Paged[tmdb.ChangedID]{Page: page, TotalPages: total, Results: []tmdb.ChangedID{{ID: id}}}
}

func TestChangeFeedRecoversRejectedContinuation(t *testing.T) {
	ctx := t.Context()
	c := newChunkTestCatalog(t)
	day := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	today := day.AddDate(0, 0, 1)
	dayKey, stateKey := changesKey(false), changesStateKey(false)
	if err := c.setMeta(ctx, dayKey, day.Format(time.DateOnly)); err != nil {
		t.Fatal(err)
	}
	// A 0.4.1 checkpoint after the closed day was replayed.
	if err := c.setMeta(ctx, stateKey, `{"deferred":[42,43],"next":{"Day":"2026-12-20T00:00:00Z","Page":1001,"TotalPages":1200,"Open":false}}`); err != nil {
		t.Fatal(err)
	}
	var calls []int
	src := changesPageFunc(func(start, end time.Time, page int) (*tmdb.Paged[tmdb.ChangedID], error) {
		calls = append(calls, page)
		switch {
		case start.Equal(day) && end.Equal(day) && page == 1:
			return changesPage(page, 1200, 1), nil
		case start.Equal(day) && end.Equal(day) && page == 1001:
			return nil, &tmdb.HTTPError{StatusCode: 400, TMDBCode: 22}
		case start.Equal(today) && end.Equal(today) && page == 1:
			return changesPage(page, 1, 44), nil
		}
		t.Fatalf("unexpected request %s..%s page %d", start, end, page)
		return nil, nil
	})
	refresh := func(_ context.Context, ids []int64) (refreshResult, error) {
		if !slices.Equal(ids, []int64{42, 43, 44}) {
			t.Fatalf("refresh IDs %v", ids)
		}
		return refreshResult{42: refreshProcessed, 44: refreshProcessed}, nil
	}
	if err := c.syncChangeFeed(ctx, src, false, today, dayKey, stateKey, refresh); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(calls, []int{1, 1001, 1}) || c.getMeta(ctx, dayKey) != "2026-12-21" {
		t.Fatalf("pages %v, checkpoint %s", calls, c.getMeta(ctx, dayKey))
	}
	var state changesState
	if err := json.Unmarshal([]byte(c.getMeta(ctx, stateKey)), &state); err != nil || state.Next != nil || !slices.Equal(state.Deferred, []int64{43}) {
		t.Fatalf("saved state %+v, err %v", state, err)
	}
}

func TestChangeFeedSplitsBeforePageLimit(t *testing.T) {
	c := newChunkTestCatalog(t)
	start := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 0, 1)
	src := changesPageFunc(func(lo, hi time.Time, page int) (*tmdb.Paged[tmdb.ChangedID], error) {
		switch {
		case lo.Equal(start) && hi.Equal(end) && page == 1:
			return changesPage(page, 700, 9999), nil
		case lo.Equal(start) && hi.Equal(start) && page <= 500:
			return changesPage(page, 600, int64(page)), nil
		case lo.Equal(start) && hi.Equal(start) && page == 501:
			return nil, &tmdb.HTTPError{StatusCode: 400, TMDBCode: 22}
		case lo.Equal(end) && hi.Equal(end) && page <= 501:
			// Keep pages the endpoint actually serves beyond the documented limit.
			return changesPage(page, 501, int64(500+page)), nil
		}
		t.Fatalf("unexpected request %s..%s page %d", lo, hi, page)
		return nil, nil
	})
	ids, next, _, err := c.changedIDs(t.Context(), src, true, start, end, nil)
	if err != nil || next != nil || len(ids) != 1001 {
		t.Fatalf("got %d IDs, next %+v, err %v", len(ids), next, err)
	}
	for i, id := range ids {
		if id != int64(i+1) {
			t.Fatalf("ID %d at position %d", id, i)
		}
	}
}

func TestChangeFeedKeepsOtherPageFailuresRetryable(t *testing.T) {
	c := newChunkTestCatalog(t)
	day := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		page int
		err  error
	}{
		{1, &tmdb.HTTPError{StatusCode: 400, TMDBCode: 22}},
		{500, &tmdb.HTTPError{StatusCode: 400, TMDBCode: 22}},
		{501, &tmdb.HTTPError{StatusCode: 400, TMDBCode: 23}},
		{501, &tmdb.HTTPError{StatusCode: 429}},
		{501, context.DeadlineExceeded},
	} {
		src := changesPageFunc(func(_, _ time.Time, page int) (*tmdb.Paged[tmdb.ChangedID], error) {
			if page == tc.page {
				return nil, tc.err
			}
			return changesPage(page, 600, int64(page)), nil
		})
		ids, next, _, err := c.changedIDs(t.Context(), src, false, day, day, nil)
		if !errors.Is(err, tc.err) || next != nil || len(ids) != 0 {
			t.Fatalf("page %d error %v returned %d IDs, next %+v, err %v", tc.page, tc.err, len(ids), next, err)
		}
	}
}

// TMDB answers some of the pages it announces with nothing (#2020). Those at the end are
// the end of the list. One in the middle keeps what is there, and its day is read once
// more. None of them ends the sync, only a missing beginning does.
func TestChangeFeedTakesEmptyPages(t *testing.T) {
	c := newChunkTestCatalog(t)
	yesterday := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	today, since := yesterday.AddDate(0, 0, 1), yesterday.AddDate(0, 0, -3)
	for _, tc := range []struct {
		name     string
		empty    func(page int) bool
		total    func(page int) int
		ids      int
		requests int
		day      time.Time // the next pass begins here; zero: nothing is saved
	}{
		{"the last pages", func(p int) bool { return p >= 17 }, func(int) int { return 19 }, 16, 19, today},
		{"most of them", func(p int) bool { return p >= 35 }, func(int) int { return 85 }, 34, 38, today},
		{"fewer than at first", func(p int) bool { return p > 31 }, func(p int) int { return 33 - p/20 }, 31, 33, today},
		{"one in the middle", func(p int) bool { return p == 7 }, func(int) int { return 12 }, 11, 12, yesterday},
		{"many in the middle", func(p int) bool { return p > 3 && p < 40 }, func(int) int { return 40 }, 4, 41, yesterday},
		{"the first", func(p int) bool { return p == 1 }, func(int) int { return 12 }, 0, 1, time.Time{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dayKey, stateKey := "test_day "+tc.name, "test_state "+tc.name
			if err := c.setMeta(t.Context(), dayKey, since.Format(time.DateOnly)); err != nil {
				t.Fatal(err)
			}
			requests := 0
			src := changesPageFunc(func(_, _ time.Time, page int) (*tmdb.Paged[tmdb.ChangedID], error) {
				requests++
				res := changesPage(page, tc.total(page), int64(page))
				if tc.empty(page) {
					res.Results = nil
				}
				return res, nil
			})
			read := 0
			err := c.syncChangeFeed(t.Context(), src, false, today, dayKey, stateKey, func(_ context.Context, ids []int64) (refreshResult, error) {
				read = len(ids)
				return nil, nil
			})
			if want := tc.day.IsZero(); (err != nil) != want || read != tc.ids || requests != tc.requests {
				t.Fatalf("%d IDs of %d requests, %v", read, requests, err)
			}
			want := tc.day
			if want.IsZero() {
				want = since
			}
			if got := c.getMeta(t.Context(), dayKey); got != want.Format(time.DateOnly) {
				t.Fatalf("the next pass begins on %s, not on %s", got, want.Format(time.DateOnly))
			}
		})
	}
}
