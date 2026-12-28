package rowtext

import (
	"strings"
	"time"
)

func Phrase(source, locale string) string {
	return Template(source).Render(locale, source)
}

var weekdays = [...]string{"Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"}

func RelativeReleaseDate(date, now time.Time, locale string) string {
	year, month, day := now.Date()
	today := time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
	y, m, d := date.Date()
	releaseDay := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	if !releaseDay.Before(today) && !releaseDay.After(today.AddDate(0, 0, 7)) {
		return Phrase(weekdays[releaseDay.Weekday()], locale)
	}
	return shortDate(date, locale)
}

func shortDate(date time.Time, locale string) string {
	if locale == "en" {
		return date.Format("Jan 2")
	}
	if strings.HasPrefix(locale, "zh") || locale == "ja" || locale == "ko" {
		return date.Format("01/02")
	}
	return date.Format("02/01")
}

func ReleaseDateLabel(date, now time.Time, lang string) string {
	locale := Locale(lang)
	return Template("Releases {date}", "date", RelativeReleaseDate(date, now, locale)).
		Render(locale, "Releases "+RelativeReleaseDate(date, now, "en"))
}

// EventTime is a coming event's day and start time, both in now's time zone.
func EventTime(start, now time.Time, lang string) string {
	locale := Locale(lang)
	start = start.In(now.Location())
	y, m, d := now.Date()
	day := RelativeReleaseDate(start, now, locale)
	switch sy, sm, sd := start.Date(); time.Date(sy, sm, sd, 0, 0, 0, 0, time.UTC) {
	case time.Date(y, m, d, 0, 0, 0, 0, time.UTC):
		day = Phrase("Today", locale)
	case time.Date(y, m, d+1, 0, 0, 0, 0, time.UTC):
		day = Phrase("Tomorrow", locale)
	case time.Date(y, m, d+7, 0, 0, 0, 0, time.UTC):
		// A bare weekday would read as today.
		day = shortDate(start, locale)
	}
	return day + " " + eventClock(start, locale)
}

// EventPosterTime is EventTime for generated posters: digits every bundled
// font can draw, and a date that stays right while the image is cached.
func EventPosterTime(start, now time.Time, lang string) string {
	locale := Locale(lang)
	start = start.In(now.Location())
	return shortDate(start, locale) + " " + eventClock(start, locale)
}

func eventClock(at time.Time, locale string) string {
	if locale == "en" {
		return at.Format("3:04 PM")
	}
	return at.Format("15:04")
}
