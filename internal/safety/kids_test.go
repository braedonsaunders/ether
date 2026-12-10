package safety

import (
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestKidsDefaultsByAgeGroup(t *testing.T) {
	for _, tc := range []struct {
		age                             string
		rating                          string
		school, weekend, inARow, paused int
		bedtime, weekendBedtime         string
		warnings                        []int
	}{
		{"preschool", "G", 60, 90, 2, 15, "19:30", "20:00", []int{10, 5, 1}},
		{"family", "PG", 120, 180, 3, 15, "20:30", "21:30", []int{10, 5, 1}},
		{"teens", "PG-13", 180, 240, 4, 30, "22:00", "23:00", []int{5, 1}},
		{"", "PG", 120, 180, 3, 15, "20:30", "21:30", []int{10, 5, 1}},
	} {
		var p Policy
		ApplyKidsDefaults(&p, "", tc.age)
		if got := KidsRating("", "", tc.age); got != tc.rating {
			t.Errorf("%q rating = %q, want %q", tc.age, got, tc.rating)
		}
		if p.DailyMinutesSchoolDay != tc.school || p.DailyMinutesWeekend != tc.weekend || p.EpisodesInARow != tc.inARow || p.PausedStopMinutes != tc.paused {
			t.Errorf("%q limits = %d/%d/%d/%d", tc.age, p.DailyMinutesSchoolDay, p.DailyMinutesWeekend, p.EpisodesInARow, p.PausedStopMinutes)
		}
		if p.Bedtime == nil || p.Bedtime.Time != tc.bedtime || p.Bedtime.WeekendTime != tc.weekendBedtime || !p.StopAtBedtime {
			t.Errorf("%q bedtime = %+v stop %v", tc.age, p.Bedtime, p.StopAtBedtime)
		}
		var minutes []int
		for _, w := range p.LimitWarnings {
			minutes = append(minutes, w.Minutes)
			if w.Text != KidsWarningText {
				t.Errorf("%q warning text = %q", tc.age, w.Text)
			}
		}
		if !slices.Equal(minutes, tc.warnings) {
			t.Errorf("%q warnings = %v, want %v", tc.age, minutes, tc.warnings)
		}
		if p.BedtimeStopMessage != "BEDTIME" || p.LimitStopMessage != "Screen time is over for today" {
			t.Errorf("%q stop messages = %q / %q", tc.age, p.BedtimeStopMessage, p.LimitStopMessage)
		}
		if p.KidsAge != NormalizeKidsAge(tc.age) {
			t.Errorf("%q kids age = %q", tc.age, p.KidsAge)
		}
		if err := p.Validate(); err != nil {
			t.Errorf("%q defaults do not validate: %v", tc.age, err)
		}
	}
}

func TestKidsDefaultsNeverOverwriteTheOwner(t *testing.T) {
	p := Policy{
		Timezone:              "UTC",
		DailyMinutesSchoolDay: 45,
		EpisodesInARow:        1,
		Bedtime:               &core.Bedtime{Time: "19:00", WakeTime: "07:00"},
		LimitWarnings:         []LimitWarning{{Minutes: 2, Text: "Two minutes"}},
		LimitStopMessage:      "Dinner!",
	}
	changes := ApplyKidsDefaults(&p, "", "family")
	if p.DailyMinutesSchoolDay != 45 || p.EpisodesInARow != 1 || p.LimitStopMessage != "Dinner!" {
		t.Fatalf("owner values changed: %+v", p)
	}
	// An owner's bedtime keeps its one time for every night.
	if p.Bedtime.Time != "19:00" || p.Bedtime.WeekendTime != "" || p.Bedtime.WakeTime != "07:00" || p.StopAtBedtime {
		t.Fatalf("owner bedtime changed: %+v stop %v", p.Bedtime, p.StopAtBedtime)
	}
	if len(p.LimitWarnings) != 1 || p.LimitWarnings[0].Text != "Two minutes" {
		t.Fatalf("owner warnings changed: %+v", p.LimitWarnings)
	}
	// Unset values are filled.
	if p.DailyMinutesWeekend != 180 || p.PausedStopMinutes != 15 || p.BedtimeStopMessage != KidsBedtimeStopText {
		t.Fatalf("unset values not filled: %+v", p)
	}
	for _, want := range []string{"dailyLimit", "pausedStop", "stopMessage"} {
		if !slices.Contains(changes, want) {
			t.Fatalf("changes = %v, want %s", changes, want)
		}
	}
	if slices.Contains(changes, "bedtime") || slices.Contains(changes, "warnings") || slices.Contains(changes, "episodesInARow") {
		t.Fatalf("changes = %v name an owner value", changes)
	}
	// Warnings turned off stay off; an old hourly schedule gets no bedtime.
	off := Policy{LimitWarningsOff: true, AllowedHours: []int{16, 17}}
	ApplyKidsDefaults(&off, "", "family")
	if len(off.LimitWarnings) != 0 || off.Bedtime != nil {
		t.Fatalf("warnings off or allowed hours overridden: %+v", off)
	}
	// The rating limit: a stricter one stays, a looser one tightens to the
	// age group's.
	if got := KidsRating("G", "", "teens"); got != "G" {
		t.Fatalf("stricter rating = %q, want it kept", got)
	}
	if got := KidsRating("R", "", "family"); got != "PG" {
		t.Fatalf("looser rating = %q, want PG", got)
	}
	if got := KidsRating("TV-Y7", "", "family"); got != "TV-Y7" {
		t.Fatalf("same-level rating = %q, want the owner's label", got)
	}
}

func TestKidsAgeGroupChangeMovesOnlyDefaults(t *testing.T) {
	var p Policy
	ApplyKidsDefaults(&p, "", "family")
	// The owner changes some values afterwards.
	p.DailyMinutesWeekend = 200
	p.Bedtime.WeekendTime = "22:15"
	changes := ApplyKidsDefaults(&p, p.KidsAge, "preschool")
	if p.KidsAge != "preschool" {
		t.Fatalf("kids age = %q", p.KidsAge)
	}
	if p.DailyMinutesSchoolDay != 60 || p.EpisodesInARow != 2 || p.PausedStopMinutes != 15 || p.Bedtime.Time != "19:30" {
		t.Fatalf("defaults did not move to the new group: %+v %+v", p, p.Bedtime)
	}
	if p.DailyMinutesWeekend != 200 || p.Bedtime.WeekendTime != "22:15" {
		t.Fatalf("owner values moved: weekend %d, weekend bedtime %q", p.DailyMinutesWeekend, p.Bedtime.WeekendTime)
	}
	if !slices.Contains(changes, "dailyLimit") || !slices.Contains(changes, "bedtime") {
		t.Fatalf("changes = %v", changes)
	}
	// Warnings move with the group while they are the old group's.
	ApplyKidsDefaults(&p, p.KidsAge, "teens")
	if len(p.LimitWarnings) != 2 || p.LimitWarnings[0].Minutes != 5 || p.PausedStopMinutes != 30 {
		t.Fatalf("teens warnings %+v, paused %d", p.LimitWarnings, p.PausedStopMinutes)
	}
	if KidsRating("G", "preschool", "teens") != "PG-13" || KidsRating("PG", "preschool", "teens") != "PG" {
		t.Fatal("rating moves only while it is at the old group's default")
	}
	// Undo takes back only values still at the group's defaults.
	cleared := ClearKidsDefaults(&p, p.KidsAge)
	if p.DailyMinutesSchoolDay != 0 || p.EpisodesInARow != 0 || p.PausedStopMinutes != 0 || len(p.LimitWarnings) != 0 || p.BedtimeStopMessage != "" || p.LimitStopMessage != "" || p.KidsAge != "" {
		t.Fatalf("undo left defaults: %+v", p)
	}
	if p.DailyMinutesWeekend != 200 || p.Bedtime == nil {
		t.Fatalf("undo took owner values: weekend %d bedtime %+v", p.DailyMinutesWeekend, p.Bedtime)
	}
	if len(cleared) == 0 {
		t.Fatal("undo reported no changes")
	}
}

func TestWeekendBedtimeAndKidsRatingCheck(t *testing.T) {
	u := &core.User{ID: 3}
	b := &core.Bedtime{Time: "20:30", WeekendTime: "21:30", WakeTime: "06:00", Timezone: "UTC"}
	thursday := time.Date(2026, 3, 12, 21, 0, 0, 0, time.UTC)
	friday := time.Date(2026, 3, 13, 21, 0, 0, 0, time.UTC)
	if !BedtimeStatus(u, b, thursday).Active {
		t.Fatal("Thursday 21:00 is past a school-night bedtime")
	}
	if st := BedtimeStatus(u, b, friday); st.Active || st.StartsAt == nil || !st.StartsAt.Equal(friday.Add(30*time.Minute)) {
		t.Fatalf("Friday 21:00 = %+v, want bedtime at 21:30", st)
	}
	if err := validateBedtime(&core.Bedtime{Time: "20:00", WeekendTime: "6:00"}); err == nil {
		t.Fatal("bad weekend time accepted")
	}
	for rating, ok := range map[string]bool{"": false, "G": true, "TV-Y": true, "PG": true, "TV-14": true, "PG-13": true, "R": false, "TV-MA": false, "NR": false} {
		if KidsRatingOK(rating) != ok {
			t.Errorf("KidsRatingOK(%q) = %v", rating, !ok)
		}
	}
}

func TestPausedStreamStops(t *testing.T) {
	s, ctx := newWatchService(t)
	p := Policy{Timezone: "UTC", PausedStopMinutes: 15}
	u := &core.User{ID: 12}
	now := time.Date(2026, 3, 10, 16, 0, 0, 0, time.UTC)
	short := []LimitStream{{ID: "p1", PausedFor: 14 * time.Minute}, {ID: "p2", Playing: true}}
	if acts, err := s.EnforceLimits(ctx, u, p, short, now, now); err != nil || len(acts) != 0 {
		t.Fatalf("short pause = %+v %v", acts, err)
	}
	long := []LimitStream{{ID: "p1", PausedFor: 15 * time.Minute}, {ID: "p2", Playing: true}}
	acts, _ := s.EnforceLimits(ctx, u, p, long, now, now.Add(time.Minute))
	if len(acts) != 1 || !acts[0].Stop || acts[0].StreamID != "p1" || acts[0].Limit != LimitPaused || acts[0].Message != "Playback stopped after 15 min paused." {
		t.Fatalf("long pause = %+v", acts)
	}
	p.PausedStopMinutes = 0
	if acts, _ := s.EnforceLimits(ctx, u, p, []LimitStream{{ID: "p3", PausedFor: 5 * time.Hour}}, now, now.Add(time.Hour)); len(acts) != 0 {
		t.Fatalf("paused stop off = %+v", acts)
	}
}

func TestKidsStopMessagesFollowTheLimit(t *testing.T) {
	s, ctx := newWatchService(t)
	var p Policy
	p.Timezone = "UTC"
	ApplyKidsDefaults(&p, "", "family")
	u := &core.User{ID: 14}
	streams := []LimitStream{{ID: "k1", Playing: true}}
	// Tuesday 20:31: bedtime stops with BEDTIME.
	night := time.Date(2026, 3, 10, 20, 31, 0, 0, time.UTC)
	acts, err := s.EnforceLimits(ctx, u, p, streams, night, night)
	if err != nil || len(acts) != 1 || !acts[0].Stop || acts[0].Message != "BEDTIME" {
		t.Fatalf("bedtime stop = %+v %v", acts, err)
	}
	// Watch time used up at 17:00 stops with the watch-time text, after
	// the kids warning text.
	day := time.Date(2026, 3, 11, 15, 0, 0, 0, time.UTC)
	if err := s.RecordWatch(ctx, u.ID, p, day, day.Add(115*time.Minute), nil); err != nil {
		t.Fatal(err)
	}
	at := day.Add(115 * time.Minute)
	acts, _ = s.EnforceLimits(ctx, u, p, []LimitStream{{ID: "k2", Playing: true}}, at, at)
	if len(acts) != 1 || acts[0].Stop || acts[0].Message != "Time's up in 5 min" {
		t.Fatalf("warning = %+v", acts)
	}
	at = day.Add(120 * time.Minute)
	acts, _ = s.EnforceLimits(ctx, u, p, []LimitStream{{ID: "k2", Playing: true}}, day.Add(115*time.Minute), at)
	if len(acts) != 1 || !acts[0].Stop || acts[0].Message != "Screen time is over for today" {
		t.Fatalf("watch-time stop = %+v", acts)
	}
}
