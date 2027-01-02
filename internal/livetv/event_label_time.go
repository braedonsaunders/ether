package livetv

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	eventMonthText   = `(?:jan(?:uary)?|feb(?:ruary)?|mar(?:ch)?|apr(?:il)?|may|june?|july?|aug(?:ust)?|sep(?:t(?:ember)?)?|oct(?:ober)?|nov(?:ember)?|dec(?:ember)?)`
	eventWeekdayText = `(?:(?:mon|tues?|wed|thur?s?|fri|sat|sun)\b\.?|(?:mon|tues|wednes|thurs|fri|satur|sun)day)`
	eventMonthDay    = `\p{Nd}{1,2}(?:st|nd|rd|th)?`
	eventDayText     = `(?:\p{Nd}{4}-\p{Nd}{2}-\p{Nd}{2}|\p{Nd}{1,2}/\p{Nd}{1,2}(?:/\p{Nd}{4})?|` +
		eventMonthDay + `\s+` + eventMonthText + `\b\.?(?:,?\s+\p{Nd}{4})?|` +
		eventMonthText + `\b\.?\s+` + eventMonthDay + `(?:,?\s+\p{Nd}{4})?|today|tomorrow|mañana)`
	eventHourText = `(?:\p{Nd}{1,2}[:.]\p{Nd}{2}(?:\s*(?:am|pm|ص|م))?|\p{Nd}{1,2}\s*(?:am|pm|ص|م))`
	// The letter zones are read in capitals only: "et" and "uk" are words.
	eventZoneText  = `(?:utc|gmt|z|[+-]\d{2}:?\d{2}|(?-i:ET|EST|EDT|CT|CST|CDT|MT|MST|MDT|PT|PST|PDT|UK|BST|WET|CET|CEST|EET|EEST))`
	eventClockText = eventHourText + `(?:\s*[-–]\s*` + eventHourText + `)?(?:\s*` + eventZoneText + `)?` +
		`(?:\s*[/|]\s*` + eventHourText + `\s*` + eventZoneText + `)?`
)

var (
	// Groups: weekday, day, weekday, clock, weekday, day.
	eventWhen = regexp.MustCompile(`(?i)(?:\s+(?:[@\-–—]\s+)?|\s*[|•,]\s*)(?:ore\s+)?` +
		`(?:(` + eventWeekdayText + `),?\s+)?` +
		`(?:(` + eventDayText + `)(?:\s*[@|,•\-–—]\s*|\s+))?` +
		`(?:(` + eventWeekdayText + `),?\s+)?` +
		`(` + eventClockText + `)` +
		`(?:,?\s+(` + eventWeekdayText + `))?` +
		`(?:(?:\s*[|,•\-–—]\s*|\s+)(` + eventDayText + `))?(?:\s+direkt)?$`)
	eventClockHint  = regexp.MustCompile(`(?i)` + eventHourText)
	eventBracket    = regexp.MustCompile(`\s*[(\[]([^()\[\]]*)[)\]]\s*$`)
	eventClockParts = regexp.MustCompile(`(?i)^(` + eventHourText + `)(?:\s*[-–]\s*(` + eventHourText + `))?\s*(` + eventZoneText + `)?` +
		`(?:\s*[/|]\s*(` + eventHourText + `)\s*(` + eventZoneText + `))?$`)
)

// A name says EST in summer too: each set of letters means the place's time.
var eventPlaces = map[string]string{
	"ET": "America/New_York", "EST": "America/New_York", "EDT": "America/New_York",
	"CT": "America/Chicago", "CST": "America/Chicago", "CDT": "America/Chicago",
	"MT": "America/Denver", "MST": "America/Denver", "MDT": "America/Denver",
	"PT": "America/Los_Angeles", "PST": "America/Los_Angeles", "PDT": "America/Los_Angeles",
	"UK": "Europe/London", "BST": "Europe/London", "WET": "Europe/Lisbon",
	"CET": "Europe/Paris", "CEST": "Europe/Paris", "EET": "Europe/Athens", "EEST": "Europe/Athens",
}

// The teams whose names end like a weekday.
const eventTeamText = `(?:connecticut sun|tampa bay sun|sheffield wed(?:nesday)?)`

var (
	eventTeam    = regexp.MustCompile(`(?i)\b` + eventTeamText + `\b`)
	eventTeamDay = regexp.MustCompile(`(?i)\b` + eventTeamText + `\.?$`)
	eventDayName = regexp.MustCompile(`(?i)\b(mon|tues|wednes|thurs|fri|satur|sun)day\b|^(mon|tue|thu|fri|sat)\b`)
	// A bare hour before a dash or "to", as in "8 - 10 PM". After "Game 3 -" it
	// is the game's number.
	eventBareRange = regexp.MustCompile(`(?i)(?:^|[\s|•,(])(?:(game|match|round|leg|race|week|day|part)\s+|(#))?(?:1[0-2]|[1-9])\s*(?:[-–—&]|to\b|till\b|until\b)\s*$`)
	eventMeridiem  = regexp.MustCompile(`(?i)(?:am|pm|ص|م)\s*$`)
)

// titleDaysAgree reports that no weekday in the title names another day than
// the one a time without a date was read as.
func titleDaysAgree(title string, start time.Time) bool {
	for _, m := range eventDayName.FindAllStringSubmatch(eventTeam.ReplaceAllString(title, ""), -1) {
		if !strings.EqualFold((m[1] + m[2])[:3], start.Weekday().String()[:3]) {
			return false
		}
	}
	return true
}

// eventTimeText is the time a name ends with.
type eventTimeText struct {
	date, clock string
	weekdays    []string
}

func splitEventTime(body string) (title string, when eventTimeText) {
	// "(8:00 PM ET)" and "8:00 PM (ET)" read like the same words without brackets.
	if b := eventBracket.FindStringSubmatchIndex(body); b != nil {
		open := body[:b[0]] + " " + body[b[2]:b[3]]
		if m := eventWhen.FindStringIndex(open); m != nil && m[0] <= b[0] {
			body = open
		}
	}
	m := eventWhen.FindStringSubmatchIndex(body)
	if m == nil {
		return body, when
	}
	group := func(i int) string {
		if m[2*i] < 0 {
			return ""
		}
		return body[m[2*i]:m[2*i+1]]
	}
	end := m[0]
	when.date, when.clock = group(2)+group(6), group(4)
	for _, i := range []int{1, 3, 5} {
		day := strings.ToLower(strings.TrimSuffix(group(i), "."))
		if day == "" {
			continue
		}
		if i == 1 && eventTeamDay.MatchString(body[:m[3]]) {
			end = m[3] // the team's name stays in the title
			continue
		}
		when.weekdays = append(when.weekdays, day[:3])
	}
	if group(2) != "" && group(6) != "" {
		when.date = "?" // two dates
	}
	if r := eventBareRange.FindStringSubmatch(body[:m[8]]); group(2) == "" && r != nil && r[1]+r[2] == "" {
		when.clock = "?" // which end of the range is this?
	}
	return strings.TrimRight(body[:end], " ,|•"), when
}

func foldEventDigits(s string) string {
	return strings.Map(func(r rune) rune {
		for _, zero := range []rune{'٠', '۰', '０'} {
			if r >= zero && r <= zero+9 {
				return '0' + r - zero
			}
		}
		return r
	}, s)
}

func eventHour(raw string) (time.Time, error) {
	s := strings.ToUpper(strings.Join(strings.Fields(raw), ""))
	s = strings.NewReplacer(".", ":", "م", "PM", "ص", "AM").Replace(s)
	layout := "15:04"
	if strings.HasSuffix(s, "M") {
		layout = "3PM"
		if strings.Contains(s, ":") {
			layout = "3:04PM"
		}
	}
	return time.Parse(layout, s)
}

// Build a civil time and round-trip both offsets either side of a
// transition. Neither a skipped minute nor a repeated one is safe to bind.
func eventWallTime(day, hour time.Time, zone *time.Location) time.Time {
	y, m, d := day.Date()
	wall := time.Date(y, m, d, hour.Hour(), hour.Minute(), 0, 0, time.UTC)
	at := time.Date(y, m, d, hour.Hour(), hour.Minute(), 0, 0, zone)
	_, off := at.Zone()
	if !at.Add(time.Duration(off) * time.Second).Equal(wall) {
		return time.Time{}
	}
	before, after := at.ZoneBounds()
	for _, edge := range []time.Time{before.Add(-time.Second), after} {
		_, other := edge.In(zone).Zone()
		if other != off {
			_, actual := wall.Add(-time.Duration(other) * time.Second).In(zone).Zone()
			if actual == other {
				return time.Time{}
			}
		}
	}
	return at
}

// eventZoneFor is the time zone a name states, nil when it can't be loaded.
func eventZoneFor(z string) *time.Location {
	if place := eventPlaces[z]; place != "" {
		zone, err := time.LoadLocation(place)
		if err != nil {
			return nil
		}
		return zone
	}
	if z[0] != '+' && z[0] != '-' {
		return time.UTC
	}
	offset := strings.ReplaceAll(z, ":", "")
	if offset[1:3] > "14" || offset[3:] > "59" {
		return nil
	}
	parsed, err := time.ParseInLocation("-0700", offset, time.UTC)
	if err != nil {
		return nil
	}
	return parsed.Location()
}

// eventDay reads a date as a name writes it. American names put the month first.
// Where both numbers could be the month, the weekday decides, or else the date
// nearer to today: providers name events days ahead, not months.
func eventDay(date string, american bool, local time.Time, weekdays []string) (time.Time, bool) {
	fields := strings.FieldsFunc(strings.ToLower(foldEventDigits(date)), func(r rune) bool { return r == ' ' || r == ',' || r == '.' || r == '/' || r == '-' })
	if len(fields) < 2 || len(fields) > 3 {
		return time.Time{}, false
	}
	month := func(s string) int {
		if len(s) < 3 {
			return 0
		}
		i := strings.Index("janfebmaraprmayjunjulaugsepoctnovdec", s[:3])
		if i < 0 || i%3 != 0 {
			return 0
		}
		return i/3 + 1
	}
	number := func(s string) int {
		n, err := strconv.Atoi(strings.TrimRight(s, "stndrh"))
		if err != nil {
			return 0
		}
		return n
	}
	on := func(y, m, d int) (time.Time, bool) {
		if y == 0 {
			y = local.Year()
			if m-int(local.Month()) > 6 {
				y--
			}
			if int(local.Month())-m > 6 {
				y++
			}
		}
		day := time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC)
		return day, m >= 1 && m <= 12 && d >= 1 && day.Month() == time.Month(m) && day.Day() == d
	}
	if len(fields) == 3 && len(fields[0]) == 4 && number(fields[0]) > 0 {
		return on(number(fields[0]), number(fields[1]), number(fields[2]))
	}
	y := 0
	if len(fields) == 3 {
		if y = number(fields[2]); y < 1000 {
			return time.Time{}, false
		}
	}
	if m := month(fields[0]); m > 0 {
		return on(y, m, number(fields[1]))
	}
	if m := month(fields[1]); m > 0 {
		return on(y, m, number(fields[0]))
	}
	first, second := number(fields[0]), number(fields[1])
	monthFirst, ok := on(y, first, second)
	dayFirst, other := on(y, second, first)
	if !ok || !other || first == second {
		// Only one order makes a date, or both make the same.
		if american {
			return monthFirst, ok
		}
		return dayFirst, other
	}
	fits := func(day time.Time) bool {
		return len(weekdays) > 0 && !slices.ContainsFunc(weekdays, func(name string) bool { return !strings.EqualFold(name, day.Weekday().String()[:3]) })
	}
	if a, b := fits(monthFirst), fits(dayFirst); a != b {
		if a {
			return monthFirst, true
		}
		return dayFirst, true
	}
	today := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC)
	switch a, b := monthFirst.Sub(today).Abs(), dayFirst.Sub(today).Abs(); {
	case a < b:
		return monthFirst, true
	case b < a:
		return dayFirst, true
	}
	return time.Time{}, false
}

// parseEventTime is the instant a name's time means, zero when in doubt.
func parseEventTime(when eventTimeText, now time.Time, zone *time.Location) (start, end time.Time) {
	parts := eventClockParts.FindStringSubmatch(foldEventDigits(when.clock))
	if parts == nil {
		return
	}
	american := false
	if z := strings.ToUpper(parts[3]); parts[3] != "" {
		if eventPlaces[parts[3]] != "" {
			z = parts[3]
			american = strings.HasPrefix(eventPlaces[z], "America/")
		}
		zone = eventZoneFor(z)
	}
	if zone == nil {
		return
	}
	first, last := parts[1], eventMeridiem.FindString(parts[2])
	// "8:00 - 10:00 PM" is in the evening at both ends; "11:00 - 1:00 PM" is unclear.
	inherit := last != "" && eventMeridiem.FindString(first) == ""
	if inherit {
		if at, err := eventHour(first); err == nil && at.Hour() >= 1 && at.Hour() <= 12 {
			first += last
		} else {
			inherit = false // a 24-hour time
		}
	}
	hour, err := eventHour(first)
	if err != nil {
		return
	}
	if finish, err := eventHour(parts[2]); inherit && (err != nil || !hour.Before(finish)) {
		return
	}
	local := now.In(zone)
	day := local
	switch strings.ToLower(when.date) {
	case "", "today":
	case "tomorrow", "mañana":
		day = local.AddDate(0, 0, 1)
	default:
		var ok bool
		if day, ok = eventDay(when.date, american, local, when.weekdays); !ok {
			return
		}
	}
	for i, name := range when.weekdays {
		want := time.Weekday(strings.Index("sunmontuewedthufrisat", name) / 3)
		if when.date == "" && i == 0 {
			ahead := (int(want) - int(local.Weekday()) + 7) % 7
			day = local.AddDate(0, 0, ahead)
			// A game that started yesterday evening is still on.
			if yesterday := local.AddDate(0, 0, -1); ahead == 6 {
				if at := eventWallTime(yesterday, hour, zone); !at.IsZero() && now.Sub(at) < 12*time.Hour {
					day = yesterday
				}
			}
		} else if day.Weekday() != want {
			return
		}
	}
	if when.date == "" && len(when.weekdays) == 0 {
		delta := (hour.Hour()-local.Hour())*60 + hour.Minute() - local.Minute()
		switch {
		case delta == 720 || delta == -720:
			return
		case delta > 720:
			day = day.AddDate(0, 0, -1)
		case delta < -720:
			day = day.AddDate(0, 0, 1)
		}
	}
	start = eventWallTime(day, hour, zone)
	if start.IsZero() {
		return
	}
	// A second time has to mean the same instant.
	if parts[4] != "" {
		z := parts[5]
		if eventPlaces[z] == "" {
			z = strings.ToUpper(z)
		}
		other := eventZoneFor(z)
		second, err := eventHour(parts[4])
		if err != nil || other == nil {
			return time.Time{}, time.Time{}
		}
		if at := start.In(other); at.Hour() != second.Hour() || at.Minute() != second.Minute() {
			return time.Time{}, time.Time{}
		}
	}
	if parts[2] == "" {
		return
	}
	finish, err := eventHour(parts[2])
	if err != nil || finish.Equal(hour) {
		return time.Time{}, time.Time{}
	}
	if finish.Before(hour) {
		day = day.AddDate(0, 0, 1)
	}
	end = eventWallTime(day, finish, zone)
	if !end.After(start) {
		return time.Time{}, time.Time{}
	}
	return
}
