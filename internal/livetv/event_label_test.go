package livetv

import (
	"encoding/json"
	"testing"
	"time"
)

func TestEventLabelTiming(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		raw, title, start string
		length            time.Duration
	}{
		{"SPORT 03 | Otters @ Comets | 29 Dec 1 PM", "Otters at Comets", "2026-12-29T13:00:00Z", 4 * time.Hour},
		{"PPV EVENT 12: Moss – Vale, 2026-12-29 19:00 -0500", "Moss – Vale", "2026-12-30T00:00:00Z", 4 * time.Hour},
		{"PPV EVENT 21 • Comets v Otters • 29/12 20:30 UTC", "Comets v Otters", "2026-12-29T20:30:00Z", 4 * time.Hour},
		{"PPV 08 | Unión Mar vs CD Roca | mañana 20:00", "Unión Mar vs CD Roca", "2026-12-29T20:00:00Z", 4 * time.Hour},
		{"مباشر ٠٣ | نجوم التل × هلال الرمل ٨:٣٠ م", "نجوم التل × هلال الرمل", "2026-12-28T20:30:00Z", 330 * time.Minute},
		{"PPV 12: Night Card | 31/12 23:00–01:00", "Night Card", "2026-12-31T23:00:00Z", 2 * time.Hour},
		{"PPV 02: Winter Final", "Winter Final", "2026-12-28T12:00:00Z", 8 * time.Hour},
	} {
		l := readChannelLabel(tc.raw, now, time.UTC)
		e := eventFromLabel(l, tc.raw, nil, now)
		if e == nil || e.Title != tc.title || e.Start.Format(time.RFC3339) != tc.start || e.End.Sub(e.Start) != tc.length || e.Estimated != l.End.IsZero() {
			t.Errorf("%s: %+v %+v", tc.raw, l, e)
			continue
		}
		if listed(e, e.Start.Add(-time.Hour-time.Second)) || !listed(e, e.Start.Add(-time.Hour)) || !listed(e, e.End) || listed(e, e.End.Add(time.Hour)) {
			t.Errorf("window %+v", e)
		}
	}
}

func TestEventLabelUncertain(t *testing.T) {
	zone, err := time.LoadLocation("Europe/London")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 10, 25, 0, 0, 0, 0, time.UTC)
	for _, raw := range []string{"PPV 02: Barton v Fellside 01:30 25/10", "PPV 02: Barton v Fellside 2026-03-29 01:30", "PPV 01: Winter Card 29/02 16:00", "SPORT 02 | Otters @", "Sport 1 HD", "SPORT 02 | Otters v Comets Replay", "Radio 3", "24/7 | Harbor"} {
		if e := eventFromLabel(readChannelLabel(raw, now, zone), raw, nil, now); e != nil {
			t.Errorf("%s: %+v", raw, e)
		}
	}
	raw := "NFL 03: Otters @ Comets 1:00 PM"
	if eventFromLabel(readChannelLabel(raw, now, nil), raw, nil, now) != nil {
		t.Error("guessed local zone")
	}
	if readChannelLabel(raw+" UTC", now, nil).Start.IsZero() {
		t.Error("ignored explicit zone")
	}
}

func TestEventLabelReplacement(t *testing.T) {
	now := time.Date(2026, 12, 28, 23, 0, 0, 0, time.UTC)
	bind := func(raw string, prev *ChannelEvent) *ChannelEvent {
		return eventFromLabel(readChannelLabel(raw, now, time.UTC), raw, prev, now)
	}
	for _, raw := range []string{"", "003", "PPV 03", "PPV 03:", "PPV 03: Offline HD", "PPV 03 | No match"} {
		if e := bind(raw, nil); e == nil || !e.Empty || listed(e, now) {
			t.Errorf("%q: %+v", raw, e)
		}
	}
	for _, raw := range []string{"PPV 03: Winter Card", "PPV 03: Winter Card 00:30"} {
		first := bind(raw, nil)
		if first == nil {
			t.Fatal(raw)
		}
		data, err := json.Marshal(first)
		if err != nil {
			t.Fatal(err)
		}
		var prev ChannelEvent
		if err = json.Unmarshal(data, &prev); err != nil {
			t.Fatal(err)
		}
		now = now.Add(24 * time.Hour)
		again := bind(raw, &prev)
		if again == nil || *again != *first || listed(again, now) {
			t.Fatalf("resurrected %+v as %+v", first, again)
		}
		next := bind("PPV 03: Spring Card", again)
		if next == nil || next.Key == again.Key || !next.FirstSeen.Equal(now) {
			t.Fatal(next)
		}
		if renewed := bind(raw, bind("PPV 03", again)); renewed == nil || !renewed.FirstSeen.Equal(now) {
			t.Fatal(renewed)
		}
	}
}

func TestEventLabelFirstSeenNormalization(t *testing.T) {
	first := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	raw := "PPV 01: Winter Card"
	old := eventFromLabel(readChannelLabel(raw, first, nil), raw, nil, first)
	later := first.Add(48 * time.Hour)
	raw = "PPV ٠١: winter  card"
	next := eventFromLabel(readChannelLabel(raw, later, nil), raw, old, later)
	if old == nil || next == nil || next.Key != old.Key || next.Title != "winter  card" || listed(next, later) || !next.FirstSeen.Equal(first) {
		t.Fatalf("changed binding %+v to %+v", old, next)
	}
	for _, raw := range []string{"PPV 01: Winter Card 29 Dec", "PPV 01: Otters vs 19:30", "PPV 01: Winter Card 19:30 XYZ"} {
		if e := eventFromLabel(readChannelLabel(raw, later, time.UTC), raw, nil, later); e != nil {
			t.Errorf("uncertain %q bound as %+v", raw, e)
		}
	}
}

func listed(e *ChannelEvent, at time.Time) bool { return e.inWindow(at, eventMargin, eventMargin) }
