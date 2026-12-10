package safety

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func newWatchService(t *testing.T) (*Service, context.Context) {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s, err := New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	return s, ctx
}

func mustZone(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Skipf("time zone %s unavailable: %v", name, err)
	}
	return loc
}

func TestRecordWatchSplitsAtLocalMidnight(t *testing.T) {
	s, ctx := newWatchService(t)
	ny := mustZone(t, "America/New_York")
	p := Policy{Timezone: "America/New_York", DailyMinutesSchoolDay: 60, DailyMinutesWeekend: 60}
	// 23:50 to 00:10 New York time: ten minutes on each local day.
	from := time.Date(2026, 3, 10, 23, 50, 0, 0, ny)
	to := from.Add(20 * time.Minute)
	if err := s.RecordWatch(ctx, 2, p, from, to, nil); err != nil {
		t.Fatal(err)
	}
	before, err := s.WatchStatus(ctx, 2, p, from.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	after, err := s.WatchStatus(ctx, 2, p, to)
	if err != nil {
		t.Fatal(err)
	}
	if before.Day != "2026-03-10" || before.UsedSeconds != 600 {
		t.Fatalf("first day = %s %ds, want 2026-03-10 600s", before.Day, before.UsedSeconds)
	}
	if after.Day != "2026-03-11" || after.UsedSeconds != 600 {
		t.Fatalf("second day = %s %ds, want 2026-03-11 600s", after.Day, after.UsedSeconds)
	}
	if want := time.Date(2026, 3, 12, 0, 0, 0, 0, ny).UTC(); !after.ResetsAt.Equal(want) {
		t.Fatalf("resets at %s, want local midnight %s", after.ResetsAt, want)
	}

	// The same instants in Tokyo all fall on one local day.
	tokyo := Policy{Timezone: "Asia/Tokyo", DailyMinutesSchoolDay: 60, DailyMinutesWeekend: 60}
	if err := s.RecordWatch(ctx, 3, tokyo, from, to, nil); err != nil {
		t.Fatal(err)
	}
	st, err := s.WatchStatus(ctx, 3, tokyo, to)
	if err != nil {
		t.Fatal(err)
	}
	if st.UsedSeconds != 1200 {
		t.Fatalf("tokyo used = %d, want 1200", st.UsedSeconds)
	}
}

func TestDailyLimitFollowsLocalWeekday(t *testing.T) {
	p := Policy{Timezone: "America/Los_Angeles", DailyMinutesSchoolDay: 60, DailyMinutesWeekend: 120}
	// Saturday 03:00 UTC is still Friday evening in Los Angeles.
	fridayEvening := time.Date(2026, 3, 14, 3, 0, 0, 0, time.UTC)
	if got := DailyLimitMinutes(p, fridayEvening); got != 60 {
		t.Fatalf("Friday evening limit = %d, want school day 60", got)
	}
	if got := DailyLimitMinutes(p, fridayEvening.Add(12*time.Hour)); got != 120 {
		t.Fatalf("Saturday limit = %d, want weekend 120", got)
	}
}

func TestDailyWatchTimeRefusesUntilMidnightAndBonusExpires(t *testing.T) {
	s, ctx := newWatchService(t)
	p := Policy{Timezone: "UTC", DailyMinutesSchoolDay: 30, DailyMinutesWeekend: 30}
	u := &core.User{ID: 4}
	start := time.Date(2026, 3, 10, 18, 0, 0, 0, time.UTC)
	if err := s.RecordWatch(ctx, u.ID, p, start, start.Add(30*time.Minute), []core.RatingKey{core.MovieKey(1)}); err != nil {
		t.Fatal(err)
	}
	now := start.Add(31 * time.Minute)
	err := s.CheckWatchTime(core.WithAdmissionItem(ctx, core.MovieKey(1)), u, p, now)
	var limit *core.ErrBedtime
	if !errors.As(err, &limit) || limit.Limit != core.TimeLimitDailyWatch {
		t.Fatalf("admission = %v, want daily watch time refusal", err)
	}
	if !errors.Is(err, core.ErrUnauthorized) || limit.Code() != core.TimeLimitDailyWatch {
		t.Fatalf("refusal must unwrap to unauthorized with its code, got %v / %q", err, limit.Code())
	}
	if want := time.Date(2026, 3, 11, 0, 0, 0, 0, time.UTC); !limit.NextAllowedAt.Equal(want) {
		t.Fatalf("next allowed = %s, want %s", limit.NextAllowedAt, want)
	}
	if !strings.Contains(err.Error(), "watch time is used up") {
		t.Fatalf("message = %q", err.Error())
	}
	// The owner is never limited.
	if err := s.CheckWatchTime(ctx, &core.User{ID: 1, IsOwner: true}, p, now); err != nil {
		t.Fatalf("owner refused: %v", err)
	}

	st, err := s.GrantBonus(ctx, u.ID, p, 30, now)
	if err != nil {
		t.Fatal(err)
	}
	if st.Exhausted || st.BonusMinutes != 30 || st.LeftSeconds != 30*60 {
		t.Fatalf("after bonus = %+v, want 30 minutes left", st)
	}
	if err := s.CheckWatchTime(ctx, u, p, now); err != nil {
		t.Fatalf("admission with bonus = %v", err)
	}
	// The day's bonus stays within 0 and 12 hours.
	if st, err = s.GrantBonus(ctx, u.ID, p, -60, now); err != nil || st.BonusMinutes != 0 {
		t.Fatalf("negative bonus = %+v, %v; want clamped to 0", st, err)
	}
	if _, err := s.GrantBonus(ctx, u.ID, p, 0, now); err == nil {
		t.Fatal("a zero bonus must be refused")
	}
	if _, err := s.GrantBonus(ctx, u.ID, p, 60, now); err != nil {
		t.Fatal(err)
	}
	// Tomorrow starts fresh: no watch time used and no bonus carried over.
	tomorrow, err := s.WatchStatus(ctx, u.ID, p, time.Date(2026, 3, 11, 0, 0, 1, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if tomorrow.UsedSeconds != 0 || tomorrow.BonusMinutes != 0 || tomorrow.Exhausted {
		t.Fatalf("tomorrow = %+v, want a fresh day", tomorrow)
	}
}

func TestEpisodesInARowSittingResetsAfterBreak(t *testing.T) {
	s, ctx := newWatchService(t)
	p := Policy{Timezone: "UTC", EpisodesInARow: 2}
	u := &core.User{ID: 5}
	ep := func(n int64) core.RatingKey { return core.RatingKey(1000 + n) }
	at := time.Date(2026, 3, 10, 16, 0, 0, 0, time.UTC)
	if err := s.RecordWatch(ctx, u.ID, p, at, at.Add(20*time.Minute), []core.RatingKey{ep(1)}); err != nil {
		t.Fatal(err)
	}
	// A ten-minute pause stays in the same sitting.
	at = at.Add(30 * time.Minute)
	if err := s.RecordWatch(ctx, u.ID, p, at, at.Add(20*time.Minute), []core.RatingKey{ep(2)}); err != nil {
		t.Fatal(err)
	}
	now := at.Add(21 * time.Minute)
	st, err := s.WatchStatus(ctx, u.ID, p, now)
	if err != nil {
		t.Fatal(err)
	}
	if !st.InARowReached || st.SittingItems != 2 || st.BreakUntil == nil {
		t.Fatalf("status = %+v, want the cap reached after two episodes", st)
	}
	var limit *core.ErrBedtime
	err = s.CheckWatchTime(core.WithAdmissionItem(ctx, ep(3)), u, p, now)
	if !errors.As(err, &limit) || limit.Limit != core.TimeLimitItemsInARow || !limit.NextAllowedAt.Equal(*st.BreakUntil) {
		t.Fatalf("third episode = %v, want an episodes-in-a-row refusal until %s", err, st.BreakUntil)
	}
	// Resuming an episode of this sitting, or a check without an item, is not a new title.
	if err := s.CheckWatchTime(core.WithAdmissionItem(ctx, ep(2)), u, p, now); err != nil {
		t.Fatalf("resume refused: %v", err)
	}
	if err := s.CheckWatchTime(ctx, u, p, now); err != nil {
		t.Fatalf("item-less check refused: %v", err)
	}
	// After a 30-minute break the sitting starts over.
	later := st.BreakUntil.Add(time.Second)
	if err := s.CheckWatchTime(core.WithAdmissionItem(ctx, ep(3)), u, p, later); err != nil {
		t.Fatalf("after the break: %v", err)
	}
	if err := s.RecordWatch(ctx, u.ID, p, later, later.Add(time.Minute), []core.RatingKey{ep(3)}); err != nil {
		t.Fatal(err)
	}
	st, err = s.WatchStatus(ctx, u.ID, p, later.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if st.SittingItems != 1 || st.InARowReached {
		t.Fatalf("new sitting = %+v, want one item", st)
	}
}

func TestLimitWarningsAreSentOncePerThresholdAcrossRestart(t *testing.T) {
	s, ctx := newWatchService(t)
	p := Policy{Timezone: "UTC", DailyMinutesSchoolDay: 20, DailyMinutesWeekend: 20}
	u := &core.User{ID: 6}
	start := time.Date(2026, 3, 10, 18, 0, 0, 0, time.UTC)
	// 13 minutes watched: 7 left, so the 10-minute warning is due.
	if err := s.RecordWatch(ctx, u.ID, p, start, start.Add(13*time.Minute), nil); err != nil {
		t.Fatal(err)
	}
	now := start.Add(13 * time.Minute)
	streams := []LimitStream{{ID: "play-1", Key: core.MovieKey(1), Playing: true}}
	acts, err := s.EnforceLimits(ctx, u, p, streams, now, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(acts) != 1 || acts[0].Stop || acts[0].Message != "7 min of watch time left today." {
		t.Fatalf("first tick = %+v, want one 10-minute warning", acts)
	}
	if acts, _ = s.EnforceLimits(ctx, u, p, streams, now, now.Add(time.Second)); len(acts) != 0 {
		t.Fatalf("repeat = %+v, want nothing", acts)
	}
	// A restart (a new service on the same database) does not repeat it.
	restarted, err := New(ctx, s.db)
	if err != nil {
		t.Fatal(err)
	}
	if acts, _ = restarted.EnforceLimits(ctx, u, p, streams, now, now.Add(2*time.Second)); len(acts) != 0 {
		t.Fatalf("after restart = %+v, want nothing", acts)
	}
	// Two more minutes of playback reach the 5-minute warning.
	acts, err = restarted.EnforceLimits(ctx, u, p, streams, now, now.Add(2*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(acts) != 1 || acts[0].Message != "5 min of watch time left today." {
		t.Fatalf("5-minute tick = %+v", acts)
	}
	// Bonus time re-arms the warnings for the new budget.
	if _, err := restarted.GrantBonus(ctx, u.ID, p, 1, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	acts, _ = restarted.EnforceLimits(ctx, u, p, streams, now.Add(2*time.Minute), now.Add(2*time.Minute))
	if len(acts) != 1 || acts[0].Message != "6 min of watch time left today." {
		t.Fatalf("after bonus = %+v, want the 10-minute warning again", acts)
	}
}

func TestLimitWarningsUseCustomTextsAndStopMessage(t *testing.T) {
	s, ctx := newWatchService(t)
	p := Policy{
		Timezone: "UTC", DailyMinutesSchoolDay: 10, DailyMinutesWeekend: 10,
		LimitWarnings:    []LimitWarning{{Minutes: 1, Text: "LAST MINUTE"}, {Minutes: 3, Text: "{minutes} min left, until {time}"}},
		LimitStopMessage: "Time for dinner!",
	}
	if err := s.Put(context.Background(), 7, p); err != nil {
		t.Fatal(err)
	}
	if got := s.Get(7).LimitWarnings; len(got) != 2 || got[0].Minutes != 3 {
		t.Fatalf("saved warnings = %+v, want earliest first", got)
	}
	u := &core.User{ID: 7}
	start := time.Date(2026, 3, 10, 18, 0, 0, 0, time.UTC)
	if err := s.RecordWatch(ctx, u.ID, p, start, start.Add(8*time.Minute), nil); err != nil {
		t.Fatal(err)
	}
	now := start.Add(8 * time.Minute)
	streams := []LimitStream{{ID: "play-2", Playing: true}}
	acts, _ := s.EnforceLimits(ctx, u, p, streams, now, now)
	if len(acts) != 1 || acts[0].Message != "2 min left, until 18:10" {
		t.Fatalf("custom warning = %+v", acts)
	}
	acts, _ = s.EnforceLimits(ctx, u, p, streams, now, now.Add(2*time.Minute))
	if len(acts) != 1 || !acts[0].Stop || acts[0].Limit != core.TimeLimitDailyWatch || acts[0].Message != "Time for dinner!" {
		t.Fatalf("stop = %+v, want the owner's stop message", acts)
	}
	// A stream that keeps playing is stopped again only after a while.
	if acts, _ = s.EnforceLimits(ctx, u, p, streams, now.Add(2*time.Minute), now.Add(2*time.Minute+15*time.Second)); len(acts) != 0 {
		t.Fatalf("immediate repeat = %+v", acts)
	}
	off := p
	off.LimitWarningsOff = true
	if warnings := off.warnings(); len(warnings) != 0 {
		t.Fatalf("warnings off = %+v", warnings)
	}
	for _, bad := range []Policy{
		{LimitWarnings: []LimitWarning{{Minutes: 5}, {Minutes: 5}}},
		{LimitWarnings: []LimitWarning{{Minutes: 0}}},
		{LimitWarnings: []LimitWarning{{Minutes: 1}, {Minutes: 2}, {Minutes: 3}, {Minutes: 4}, {Minutes: 5}, {Minutes: 6}}},
		{DailyMinutesSchoolDay: -1},
		{EpisodesInARow: 51},
	} {
		if err := s.Put(ctx, 8, bad); err == nil {
			t.Fatalf("Put(%+v) accepted an invalid limit", bad)
		}
	}
}

func TestEpisodesInARowWarnsOnLastAndStopsTheNext(t *testing.T) {
	s, ctx := newWatchService(t)
	p := Policy{Timezone: "UTC", EpisodesInARow: 2}
	u := &core.User{ID: 9}
	at := time.Date(2026, 3, 10, 16, 0, 0, 0, time.UTC)
	ep := func(n int64) core.RatingKey { return core.RatingKey(2000 + n) }
	if err := s.RecordWatch(ctx, u.ID, p, at, at.Add(time.Minute), []core.RatingKey{ep(1)}); err != nil {
		t.Fatal(err)
	}
	at = at.Add(time.Minute)
	acts, err := s.EnforceLimits(ctx, u, p, []LimitStream{{ID: "s2", Key: ep(2), Playing: true}}, at, at.Add(15*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if len(acts) != 1 || acts[0].Stop || acts[0].Limit != core.TimeLimitItemsInARow {
		t.Fatalf("last episode = %+v, want one last-episode warning", acts)
	}
	at = at.Add(15 * time.Second)
	acts, _ = s.EnforceLimits(ctx, u, p, []LimitStream{{ID: "s3", Key: ep(3), Playing: true}}, at, at.Add(15*time.Second))
	if len(acts) != 1 || !acts[0].Stop || acts[0].StreamID != "s3" || acts[0].Limit != core.TimeLimitItemsInARow {
		t.Fatalf("third episode = %+v, want it stopped", acts)
	}
}

func TestBedtimeWarnsAndStopsOnlyWhenAsked(t *testing.T) {
	s, ctx := newWatchService(t)
	p := Policy{Bedtime: &core.Bedtime{Time: "20:00", WakeTime: "07:00", Timezone: "UTC"}}
	u := &core.User{ID: 10}
	streams := []LimitStream{{ID: "bt", Playing: true}}
	before := time.Date(2026, 3, 10, 19, 55, 0, 0, time.UTC)
	acts, err := s.EnforceLimits(ctx, u, p, streams, before, before)
	if err != nil {
		t.Fatal(err)
	}
	if len(acts) != 1 || acts[0].Stop || !strings.Contains(acts[0].Message, "can finish") {
		t.Fatalf("bedtime warning = %+v", acts)
	}
	during := time.Date(2026, 3, 10, 20, 1, 0, 0, time.UTC)
	if acts, _ = s.EnforceLimits(ctx, u, p, streams, during, during); len(acts) != 0 {
		t.Fatalf("bedtime without stop = %+v, want the stream left to finish", acts)
	}
	p.StopAtBedtime = true
	acts, _ = s.EnforceLimits(ctx, u, p, streams, during, during)
	if len(acts) != 1 || !acts[0].Stop || acts[0].Message != "It is bedtime. Playback is allowed again at 07:00." {
		t.Fatalf("bedtime stop = %+v", acts)
	}
}
