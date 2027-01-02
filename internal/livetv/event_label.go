// SPDX-License-Identifier: GPL-3.0-only
// Portions copyright (C) 2026 Kakasanti (drondeseries) and Sports & Live Events contributors
// v0.11.0 src/plugin.ts at 151d3b8.
// Modified by Ether on 2026-12-28 for native Go label reading and slot expiry.
// See LICENSE and THIRD_PARTY_NOTICES.md.

package livetv

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
	"time"

	"golang.org/x/text/unicode/norm"
)

// Months other languages write after the day.
const eventForeignMonth = `(?:januar|februar|märz|mär|mai|juni|juli|oktober|okt|dezember|dez|janvier|février|mars|avril|juin|juillet|août|octobre|novembre|septembre|décembre|déc|gennaio|febbraio|marzo|aprile|maggio|mag|giugno|giu|luglio|lug|agosto|ago|settembre|ottobre|ott|dicembre|dic|enero|ene|febrero|abril|abr|mayo|junio|julio|septiembre|octubre|noviembre|diciembre|mrt|mei)`

var (
	eventSlotPrefix = regexp.MustCompile(`^(?:([A-Z]{2,3})\s+)??(?i:(ppv(?:\s+event)?|event|evento|sports?|nfl|مباشر)\s*#?\p{Nd}{1,5})(?:\s*[:|│•–—-]\s*|$)`)
	eventNumber     = regexp.MustCompile(`^\p{Nd}{1,5}$`)
	eventBlank      = regexp.MustCompile(`(?i)^(?:no (?:event|game|match|live event|events? scheduled)|(?:currently )?offline|standby|coming soon|to be announced|tba|tbd|blank(?: channel)?|off air|open|empty|kein spiel|pause|nicht belegt|demnächst|à venir|aucun match|hors antenne|libre|sin evento|próximamente|en pausa|nessun evento|a breve|pausa|vuoto|inget evenemang|paus|ledig|kommer snart|لا يوجد حدث|قريباً|متوقف|فارغ)!*$`)
	eventVersus     = regexp.MustCompile(`(?i)\s+(?:@|at|v|vs\.?|×|ضد|[-–—])\s+`)
	eventRepeat     = regexp.MustCompile(`(?i)(?:^|[ |•(])(?:replay|repeat|rebroadcast|wiederholung)(?:$|[ )|•])`)
	eventAway       = regexp.MustCompile(`\s+@\s+`)
	// A day left in the title, in whatever way, is a day the time was not read
	// with; so is a weekday standing on its own there.
	eventDateHint = regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}])(?:\d{4}-\d{1,2}-\d{1,2}|\d{1,2}[/-]\d{1,2}(?:[/-]\d{2,4})?|\d{1,2}\.\d{1,2}(?:\.(?:\d{2,4})?)?|` +
		eventMonthDay + ` ?` + eventMonthText + `\.?|` + eventMonthText + `\.? ?` + eventMonthDay + `|` +
		`\d{1,2}\.? ?` + eventForeignMonth + `\.?|` + eventWeekdayText + `,? ?\d{1,2}(?:st|nd|rd|th)|` +
		`tomorrow|mañana|demain|morgen|domani|imorgon|amanhã|jutro)(?:$|[^\p{L}\p{N}])` +
		`|\b\d{1,2}(?:st|nd|rd|th)$` +
		`|(?:^|[|•:,(\[])\s*` + eventWeekdayText + `\s*(?:$|[|•:,)\]]| [-–—])`)
	eventIncomplete = regexp.MustCompile(`(?i)(?:^|\s)(?:@|v|vs\.?|×|ضد)$`)
)

func emptyEventText(s string) bool {
	return s == "" || eventNumber.MatchString(s) || eventBlank.MatchString(strings.Join(strings.Fields(s), " "))
}

// Recognising a slot is separate from applying a selected group's policy.
// A regular numbered sports station can have a quality marker too.
func readEventSlot(l *channelLabel, name, body string, now time.Time, zone *time.Location) bool {
	if emptyEventText(name) || emptyEventText(body) {
		l.Empty = true
		return true
	}
	m := eventSlotPrefix.FindStringSubmatch(body)
	if m != nil && m[1] != "" {
		if !isDuplicateRegionCode(strings.ToLower(m[1])) {
			return false
		}
		l.Region = m[1]
	}
	if m != nil {
		body = body[len(m[0]):]
		if emptyEventText(body) {
			l.Empty = body != "" || strings.HasPrefix(strings.ToLower(m[2]), "ppv") || strings.HasPrefix(strings.ToLower(m[2]), "event") || strings.ContainsAny(m[0], ":|│•–—-")
			return true
		}
	}
	if eventRepeat.MatchString(body) {
		return true
	}
	title, when := splitEventTime(body)
	if m == nil && when.clock == "" {
		return false
	}
	sides := eventVersus.Split(title, 2)
	match := len(sides) == 2 && sides[0] != "" && sides[1] != ""
	if !match && (m == nil || !strings.HasPrefix(strings.ToLower(m[2]), "ppv") && !strings.HasPrefix(strings.ToLower(m[2]), "event")) {
		return m != nil
	}
	if emptyEventText(title) || eventIncomplete.MatchString(title) || eventDateHint.MatchString(title) || eventClockHint.MatchString(title) {
		return true
	}
	l.EventTitle = eventAway.ReplaceAllString(title, " at ")
	if when.clock != "" {
		l.TimeOnly = when.date == "" && len(when.weekdays) == 0
		l.dated = strings.ContainsAny(foldEventDigits(when.date), "0123456789")
		parts := eventClockParts.FindStringSubmatch(foldEventDigits(when.clock))
		l.zoned = parts != nil && parts[3] != ""
		l.Start, l.End = parseEventTime(when, now, zone)
		if when.date == "" && len(when.weekdays) == 0 && !l.Start.IsZero() && !titleDaysAgree(title, l.Start) {
			l.Start, l.End = time.Time{}, time.Time{}
		}
	}
	return true
}

func normalizedSlotText(s string) string {
	return strings.Join(strings.Fields(foldEventDigits(strings.ToLower(norm.NFKC.String(s)))), " ")
}

// The caller supplies the last binding for this channel only. The key is
// label evidence, never sufficient on its own to group different channels.
func eventFromLabel(label channelLabel, raw string, previous *ChannelEvent, now time.Time) *ChannelEvent {
	if label.Radio || label.Continuous || len(raw) > maxChannelLabelBytes {
		return nil
	}
	if label.Empty {
		return &ChannelEvent{Empty: true}
	}
	if label.EventTitle == "" {
		return nil
	}
	sum := sha256.Sum256([]byte(normalizedSlotText(raw) + "\x00" + normalizedSlotText(label.EventTitle)))
	key := hex.EncodeToString(sum[:16])
	if previous != nil && !previous.Empty && previous.Key == key {
		saved := *previous
		saved.Title = label.EventTitle
		return &saved
	}
	e := &ChannelEvent{Key: key, Title: label.EventTitle, FirstSeen: now.UTC(), Start: label.Start.UTC(), End: label.End.UTC(), Estimated: label.End.IsZero()}
	switch {
	case e.Start.IsZero():
		if label.TimeOnly || eventClockHint.MatchString(raw) {
			return nil
		}
		e.InferredStart = true
		e.Start = e.FirstSeen
		e.End = e.Start.Add(8 * time.Hour)
	case label.TimeOnly:
		limit := e.FirstSeen.Add(14 * time.Hour)
		if e.End.IsZero() || e.End.After(limit) {
			e.End = limit
		}
	case e.End.IsZero():
		e.End = e.Start.Add(4 * time.Hour)
	}
	if !e.End.After(e.Start) {
		return nil
	}
	return e
}
