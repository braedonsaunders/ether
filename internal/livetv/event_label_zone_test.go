package livetv

import (
	"testing"
	"time"
)

// The times American, British and European providers write. An empty start
// means the name is not scheduled: in doubt there is no time.
func TestEventLabelZonesAndDates(t *testing.T) {
	tuesday := time.Date(2026, 12, 29, 15, 0, 0, 0, time.UTC)
	spring := time.Date(2026, 3, 7, 15, 0, 0, 0, time.UTC)
	autumn := time.Date(2026, 10, 31, 15, 0, 0, 0, time.UTC)
	dec30 := time.Date(2026, 12, 30, 15, 0, 0, 0, time.UTC)
	jan10 := time.Date(2027, 1, 10, 15, 0, 0, 0, time.UTC)
	jan13 := time.Date(2027, 1, 13, 15, 0, 0, 0, time.UTC)
	feb2 := time.Date(2027, 2, 2, 15, 0, 0, 0, time.UTC)
	friday := time.Date(2027, 1, 1, 15, 0, 0, 0, time.UTC)
	saturdayNight := time.Date(2027, 1, 3, 5, 5, 0, 0, time.UTC) // Sunday 00:05 in New York
	sundayLate := time.Date(2027, 1, 3, 23, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		now              time.Time
		raw, title, want string
	}{
		{tuesday, "PPV 02: Harbor Fight Night 8:00 PM ET", "Harbor Fight Night", "2026-12-30T01:00:00Z"},
		{tuesday, "PPV 02: Harbor Fight Night (8:00 PM ET)", "Harbor Fight Night", "2026-12-30T01:00:00Z"},
		{tuesday, "PPV 01: Otters vs Comets @ 8PM EST", "Otters vs Comets", "2026-12-30T01:00:00Z"},
		{tuesday, "PPV 01: Otters vs Comets 7PM CT", "Otters vs Comets", "2026-12-30T01:00:00Z"},
		{tuesday, "PPV 01: Otters vs Comets 6PM MST", "Otters vs Comets", "2026-12-30T01:00:00Z"},
		{tuesday, "PPV 01: Otters vs Comets [5PM PT]", "Otters vs Comets", "2026-12-30T01:00:00Z"},
		{tuesday, "PPV 01: Otters vs Comets 20:00 UK", "Otters vs Comets", "2026-12-29T20:00:00Z"},
		{tuesday, "PPV 01: Otters vs Comets 21:00 CET", "Otters vs Comets", "2026-12-29T20:00:00Z"},
		{tuesday, "PPV 01: Otters vs Comets 8PM ET / 5PM PT", "Otters vs Comets", "2026-12-30T01:00:00Z"},
		{tuesday, "PPV 01: Otters vs Comets 8PM ET / 6PM PT", "", ""},
		{tuesday, "PPV 01: Otters vs Comets 8:00 PM (ET)", "Otters vs Comets", "2026-12-30T01:00:00Z"},
		{tuesday, "PPV 01: Dec 30: Otters vs Comets 8PM ET", "", ""},
		{tuesday, "PPV 01: Otters vs Comets (Dec 30) Early Card 8PM ET", "", ""},
		{tuesday, "PPV 01: Saturday: Otters vs Comets 8PM ET", "", ""},
		{tuesday, "PPV 01: Otters vs Comets Dec30 8PM ET", "", ""},
		{tuesday, "PPV 01: Otters vs Comets Wednesday 30th 8PM ET", "", ""},
		{tuesday, "PPV 01: Friday Night Fights 8PM ET", "", ""},
		{friday, "PPV 01: Friday Night Fights 8PM ET", "Friday Night Fights", "2027-01-02T01:00:00Z"},
		{tuesday, "PPV 01: Saturday Otters vs Comets 8PM ET", "", ""},
		{tuesday, "PPV 01: Otters vs Comets 30-12-2026 20:00 CET", "", ""},
		{tuesday, "PPV 01: Otters vs Comets 12-30 8PM ET", "", ""},
		{tuesday, "PPV 01: Otters vs Comets 5.1 20:00 CET", "", ""},
		{tuesday, "PPV 01: Otters vs Comets 30 Dic ore 20:00 CET", "", ""},
		{tuesday, "PPV 01: Otters vs Comets 30. Dez 20:00 CET direkt", "", ""},
		{tuesday, "PPV 01: Otters vs Comets demain 20:00 CET", "", ""},
		{tuesday, "PPV 01: Otters vs Comets 30th 8PM ET", "", ""},
		{saturdayNight, "PPV 01: Otters vs Comets Sat 11PM ET", "Otters vs Comets", "2027-01-03T04:00:00Z"},
		{tuesday, "PPV 01: Otters vs Comets 8:00-10:00 PM ET", "Otters vs Comets", "2026-12-30T01:00:00Z"},
		{tuesday, "PPV 01: Otters vs Comets 8:00 - 10 PM ET", "Otters vs Comets", "2026-12-30T01:00:00Z"},
		{tuesday, "PPV 01: Otters vs Comets 8 - 10 PM ET", "", ""},
		{tuesday, "PPV 01: Otters vs Comets 8 to 10 PM ET", "", ""},
		{tuesday, "PPV 01: Otters vs Comets 11:00 - 1:00 PM ET", "", ""},
		{tuesday, "PPV 01: Otters vs Comets Game 3 - 8 PM ET", "Otters vs Comets Game 3", "2026-12-30T01:00:00Z"},
		{tuesday, "PPV 01: Otters vs Comets 8PM IST", "", ""},
		{tuesday, "PPV 01: Otters vs Comets 8PM AST", "", ""},
		{tuesday, "Otters at Comets Dec 30 8PM ET", "Otters at Comets", "2026-12-31T01:00:00Z"},
		{tuesday, "Otters at Comets December 30 8:00 PM ET", "Otters at Comets", "2026-12-31T01:00:00Z"},
		{tuesday, "PPV 01: Otters vs Comets | 30 Dec | 20:00 UTC", "Otters vs Comets", "2026-12-30T20:00:00Z"},
		{tuesday, "PPV 01: Otters vs Comets 12/31 8PM ET", "Otters vs Comets", "2027-01-01T01:00:00Z"},
		// Both numbers could be the month: the weekday, or else the nearer date.
		{tuesday, "PPV 01: Otters vs Comets 01/02 20:00", "Otters vs Comets", "2027-01-02T20:00:00Z"},
		{dec30, "PPV 01: Otters vs Comets 02/01 20:00 UTC", "Otters vs Comets", "2027-01-02T20:00:00Z"},
		{dec30, "PPV 01: Otters vs Comets 01/02 20:00 UTC", "Otters vs Comets", "2027-01-02T20:00:00Z"},
		{dec30, "PPV 01: Otters vs Comets 02/01 8PM ET", "Otters vs Comets", "2027-01-03T01:00:00Z"},
		{dec30, "PPV 01: Otters vs Comets Mon 02/01 20:00 UTC", "Otters vs Comets", "2027-02-01T20:00:00Z"},
		{jan10, "PPV 01: Otters vs Comets 01/12 20:00 UTC", "Otters vs Comets", "2027-01-12T20:00:00Z"},
		{jan13, "PPV 01: Otters vs Comets 13/01 20:00 UTC", "Otters vs Comets", "2027-01-13T20:00:00Z"},
		{feb2, "PPV 01: Otters vs Comets 02/02 20:00 UTC", "Otters vs Comets", "2027-02-02T20:00:00Z"},
		{tuesday, "PPV 01: Otters vs Comets 12/31 20:00", "", ""},
		{tuesday, "PPV 01: Otters vs Comets 12/31/26 8PM ET", "", ""},
		{tuesday, "PPV 01: Otters vs Comets Sat 8PM ET", "Otters vs Comets", "2027-01-03T01:00:00Z"},
		{tuesday, "PPV 01: Otters vs Comets 8PM ET Saturday", "Otters vs Comets", "2027-01-03T01:00:00Z"},
		{tuesday, "PPV 01: Otters vs Comets Thu, Dec 31 8PM ET", "Otters vs Comets", "2027-01-01T01:00:00Z"},
		{tuesday, "PPV 01: Otters vs Comets Fri Dec 31 8PM ET", "", ""},
		{tuesday, "PPV 01: Otters @ Connecticut Sun 19:00 UTC", "Otters at Connecticut Sun", "2026-12-29T19:00:00Z"},
		{sundayLate, "PPV 01: Otters @ Connecticut Sun 01:00 UTC", "Otters at Connecticut Sun", "2027-01-04T01:00:00Z"},
		{tuesday, "PPV 01: Otters @ Connecticut Sun Dec 30 7PM ET", "Otters at Connecticut Sun", "2026-12-31T00:00:00Z"},
		{tuesday, "PPV 01: Otters v Sheffield Wednesday 3PM UK", "Otters v Sheffield Wednesday", "2026-12-29T15:00:00Z"},
		{tuesday, "PPV 01: Otters vs Comets Sun 8PM ET", "Otters vs Comets", "2027-01-04T01:00:00Z"},
		{tuesday, "PPV 01: Otters vs Comets Wed Dec 30 8PM ET", "Otters vs Comets", "2026-12-31T01:00:00Z"},
		{tuesday, "PPV 01: Otters vs Comets Wed Dec 31 8PM ET", "", ""},
		{spring, "PPV 01: Otters vs Comets Mar 8 2:30 AM ET", "", ""},
		{spring, "PPV 01: Otters vs Comets Mar 8 8PM ET", "Otters vs Comets", "2026-03-09T00:00:00Z"},
		{autumn, "PPV 01: Otters vs Comets Nov 1 1:30 AM ET", "", ""},
		{autumn, "PPV 01: Otters vs Comets Nov 1 8PM EDT", "Otters vs Comets", "2026-11-02T01:00:00Z"},
	} {
		title, start := "", ""
		if e := eventFromLabel(readChannelLabel(tc.raw, tc.now, time.UTC), tc.raw, nil, tc.now); e != nil {
			title, start = e.Title, e.Start.UTC().Format(time.RFC3339)
		}
		if title != tc.title || start != tc.want {
			t.Errorf("%q: %q %s, want %q %s", tc.raw, title, start, tc.title, tc.want)
		}
	}
}
