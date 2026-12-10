package safety

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// 2026-03-12 is a Thursday.
func TestDailyLimitFollowsTheWeekendChoice(t *testing.T) {
	cairo := mustZone(t, "Africa/Cairo")
	day := func(d, h, m int) time.Time { return time.Date(2026, 3, d, h, m, 0, 0, cairo) }
	for _, tc := range []struct {
		weekend string
		at      time.Time
		want    int
	}{
		// Saturday and Sunday, also for an empty choice.
		{"", day(12, 23, 59), 60},                  // Thursday
		{"", day(13, 0, 0), 60},                    // Friday
		{"", day(13, 23, 59), 60},                  // Friday night
		{"", day(14, 0, 0), 120},                   // Saturday
		{"", day(15, 23, 59), 120},                 // Sunday
		{"", day(16, 0, 0), 60},                    // Monday
		{core.WeekendSatSun, day(13, 12, 0), 60},   // Friday
		{core.WeekendSatSun, day(15, 12, 0), 120},  // Sunday
		{core.WeekendFriSat, day(12, 23, 59), 60},  // Thursday
		{core.WeekendFriSat, day(13, 0, 0), 120},   // Friday
		{core.WeekendFriSat, day(14, 23, 59), 120}, // Saturday
		{core.WeekendFriSat, day(15, 0, 0), 60},    // Sunday is a school day
		{core.WeekendFriSat, day(16, 12, 0), 60},   // Monday
	} {
		p := Policy{Timezone: "Africa/Cairo", Weekend: tc.weekend, DailyMinutesSchoolDay: 60, DailyMinutesWeekend: 120}
		if got := DailyLimitMinutes(p, tc.at.UTC()); got != tc.want {
			t.Errorf("weekend %q at %s: limit %d, want %d", tc.weekend, tc.at.Format("Mon 15:04"), got, tc.want)
		}
	}
}

func TestBedtimeWeekendNightsFollowTheWeekendChoice(t *testing.T) {
	u := &core.User{ID: 3}
	bedtime := &core.Bedtime{Time: "20:30", WeekendTime: "21:30", WakeTime: "06:00", Timezone: "UTC"}
	// At 21:00 a school night's bedtime (20:30) has started and a weekend
	// night's (21:30) has not.
	night := func(d int) time.Time { return time.Date(2026, 3, d, 21, 0, 0, 0, time.UTC) }
	for _, tc := range []struct {
		weekend string
		at      time.Time
		weekday time.Weekday
		active  bool
	}{
		{"", night(11), time.Wednesday, true},
		{"", night(12), time.Thursday, true},
		{"", night(13), time.Friday, false},
		{"", night(14), time.Saturday, false},
		{"", night(15), time.Sunday, true},
		{core.WeekendSatSun, night(12), time.Thursday, true},
		{core.WeekendSatSun, night(13), time.Friday, false},
		{core.WeekendFriSat, night(11), time.Wednesday, true},
		{core.WeekendFriSat, night(12), time.Thursday, false},
		{core.WeekendFriSat, night(13), time.Friday, false},
		{core.WeekendFriSat, night(14), time.Saturday, true},
		{core.WeekendFriSat, night(15), time.Sunday, true},
	} {
		if tc.at.Weekday() != tc.weekday {
			t.Fatalf("%s is not a %s", tc.at, tc.weekday)
		}
		p := Policy{Bedtime: bedtime, Weekend: tc.weekend}
		st := PlaybackTimeState(u, p, tc.at)
		if st.Active != tc.active {
			t.Errorf("weekend %q, %s 21:00: active %v, want %v", tc.weekend, tc.weekday, st.Active, tc.active)
		}
		if !tc.active && (st.StartsAt == nil || !st.StartsAt.Equal(tc.at.Add(30*time.Minute))) {
			t.Errorf("weekend %q, %s: starts %v, want 21:30", tc.weekend, tc.weekday, st.StartsAt)
		}
	}
	// A countdown on Thursday afternoon points at that night's bedtime:
	// 21:30 with Friday and Saturday, 20:30 with Saturday and Sunday.
	afternoon := time.Date(2026, 3, 12, 15, 0, 0, 0, time.UTC)
	for weekend, want := range map[string]time.Time{
		core.WeekendFriSat: time.Date(2026, 3, 12, 21, 30, 0, 0, time.UTC),
		core.WeekendSatSun: time.Date(2026, 3, 12, 20, 30, 0, 0, time.UTC),
	} {
		st := PlaybackTimeState(u, Policy{Bedtime: bedtime, Weekend: weekend}, afternoon)
		if st.Active || st.StartsAt == nil || !st.StartsAt.Equal(want) {
			t.Errorf("weekend %q Thursday countdown = %+v, want %s", weekend, st, want)
		}
	}
	// Past midnight the night's window still holds until wake time.
	friSatEarly := time.Date(2026, 3, 13, 0, 30, 0, 0, time.UTC)
	if st := PlaybackTimeState(u, Policy{Bedtime: bedtime, Weekend: core.WeekendFriSat}, friSatEarly); !st.Active {
		t.Errorf("Friday 00:30 after a Thursday weekend bedtime = %+v, want active", st)
	}
}

func TestWeekendChoiceIsValidatedAndLivesOnThePolicy(t *testing.T) {
	s, ctx := newWatchService(t)
	if err := s.Put(ctx, 4, Policy{Weekend: "sun-mon"}); err == nil {
		t.Fatal("an unknown weekend was accepted")
	}
	b := &core.Bedtime{Time: "20:00", WakeTime: "06:00", Weekend: core.WeekendSatSun}
	if err := s.Put(ctx, 4, Policy{Weekend: core.WeekendFriSat, Bedtime: b, Timezone: "Africa/Cairo"}); err != nil {
		t.Fatal(err)
	}
	p := s.Get(4)
	if p.Weekend != core.WeekendFriSat || p.Bedtime == nil || p.Bedtime.Weekend != "" {
		t.Fatalf("stored = weekend %q bedtime %+v, want the weekend on the policy only", p.Weekend, p.Bedtime)
	}
	if sent := PolicyBedtime(p); sent == nil || sent.Weekend != core.WeekendFriSat || sent.Timezone != "Africa/Cairo" {
		t.Fatalf("sent bedtime = %+v, want the policy's weekend and zone", sent)
	}
	if PolicyBedtime(Policy{}) != nil {
		t.Fatal("no bedtime sent a bedtime")
	}
}
