package releasepolicy

import (
	"cmp"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// PostedBeforeBroadcast is the reason of a copy that may be a fake: the episode
// wasn't out when it was posted, or isn't yet.
const PostedBeforeBroadcast = "posted before the episode was out"

// UnnamedTooSoon is the reason of a copy that names nobody and was posted before the
// episode's day. It stays doubted where others are played for want of better ones.
const UnnamedTooSoon = "names nobody and was posted before the day"

// PackWithoutList is the reason of a Usenet pack that doesn't say which episodes it has.
const PackWithoutList = "season pack does not list the episode"

// EpisodeRule holds the measured numbers of the judgement of an episode's copies.
type EpisodeRule struct {
	// Lead is how long before its listed day an episode can be out: a streaming
	// service has it days before the broadcast that is listed.
	Lead time.Duration
	// Oldest is how long before it a copy can be the episode's at all. An older one is
	// of another series of the same name.
	Oldest time.Duration
	// Settled is how long after its day an episode's copies count whatever they are.
	Settled time.Duration
}

// DefaultEpisodeRule: a season that is broadcast weekly can be out whole at a
// streaming service on its first day.
var DefaultEpisodeRule = EpisodeRule{Lead: 30 * 24 * time.Hour, Oldest: 365 * 24 * time.Hour, Settled: 7 * 24 * time.Hour}

// EpisodeDay is the day an episode is listed for, where its series is made. With
// several countries it begins in the first and ends in the last of them. The zero
// value is an episode without a date.
type EpisodeDay struct {
	Start, End time.Time
	// Shown tells that a real copy was there before the listed day: Start is when.
	Shown bool
}

// EpisodeFacts is what the series says about its episode's day.
type EpisodeFacts struct {
	Countries []string
	// SeasonEnd is the listed date of the season's last episode, zero when unknown.
	SeasonEnd time.Time
}

// EpisodeDayFor reads the listed day. A listed hour, or the time at which the
// episode has been shown to be out, is both its start and its end.
func EpisodeDayFor(ep *core.Title, facts EpisodeFacts) EpisodeDay {
	date := cmp.Or(ep.EpisodeAirDate, ep.Released)
	if !ep.Released.IsZero() && ep.Released.Before(date) {
		return EpisodeDay{ep.Released, ep.Released, true}
	}
	return listedDay(date, facts.Countries, ep.Language)
}

// SurelyBeforeItsDay reports a copy that was posted before its episode's listed date had
// begun anywhere on earth. Only that speaks against an episode that is shown. An earlier
// version may not have stored the listed date, the country or the end of the season, and
// what isn't stored says nothing. An hour in the place of the date is when such a version
// opened the episode, or nobody knows what it is.
func SurelyBeforeItsDay(ep *core.Title, r core.Release) bool {
	const firstClock = 14 * time.Hour // ahead of UTC
	listed, posted := ep.EpisodeAirDate.UTC(), PostedAt(r)
	if ep.EpisodeAirDate.IsZero() || !listed.Equal(listed.Truncate(24*time.Hour)) || posted.IsZero() {
		return false
	}
	return posted.Before(listed.Add(-firstClock))
}

func listedDay(date time.Time, countries []string, language string) EpisodeDay {
	date = date.UTC()
	switch {
	case date.IsZero():
		return EpisodeDay{}
	case !date.Equal(date.Truncate(24 * time.Hour)):
		return EpisodeDay{Start: date, End: date}
	}
	first, last := seriesClocks(countries, language)
	return EpisodeDay{Start: date.Add(-first), End: date.Add(24*time.Hour - last)}
}

// seriesClocks is how far the clocks where a series is made are ahead of UTC. TMDB
// lists a date there and no hour. Summer time doesn't matter: only a copy that
// names nobody waits for the day to end.
func seriesClocks(countries []string, language string) (first, last time.Duration) {
	known := false
	for _, country := range countries {
		hours, ok := countryClocks[cmp.Or(countryCodes[country], country)]
		if !ok {
			continue
		}
		clock := time.Duration(hours * float64(time.Hour))
		if !known {
			first, last, known = clock, clock, true
		}
		first, last = max(first, clock), min(last, clock)
	}
	if !known {
		language, _, _ = strings.Cut(strings.ToLower(language), "-")
		first = time.Duration(languageClocks[language] * float64(time.Hour))
		last = first
	}
	return first, last
}

// countryCodes are the countries of countryClocks as TMDB's lists name them. The names
// come only with the details of a series.
var countryCodes = map[string]string{
	"US": "United States of America", "CA": "Canada", "MX": "Mexico", "CO": "Colombia", "CL": "Chile", "AR": "Argentina", "BR": "Brazil",
	"GB": "United Kingdom", "IE": "Ireland", "PT": "Portugal",
	"DE": "Germany", "FR": "France", "ES": "Spain", "IT": "Italy", "NL": "Netherlands", "BE": "Belgium", "AT": "Austria", "CH": "Switzerland", "PL": "Poland",
	"DK": "Denmark", "NO": "Norway", "SE": "Sweden", "CZ": "Czech Republic", "HU": "Hungary", "FI": "Finland", "GR": "Greece", "IL": "Israel", "UA": "Ukraine", "RO": "Romania",
	"TR": "Turkey", "RU": "Russia", "PK": "Pakistan", "IN": "India", "TH": "Thailand", "VN": "Vietnam", "ID": "Indonesia",
	"CN": "China", "HK": "Hong Kong", "TW": "Taiwan", "SG": "Singapore", "MY": "Malaysia", "PH": "Philippines",
	"JP": "Japan", "KR": "South Korea", "AU": "Australia", "NZ": "New Zealand",
}

var countryClocks = map[string]float64{
	"United States of America": -5, "United States": -5, "Canada": -5, "Mexico": -6, "Colombia": -5, "Chile": -4, "Argentina": -3, "Brazil": -3,
	"United Kingdom": 0, "Ireland": 0, "Portugal": 0,
	"Germany": 1, "France": 1, "Spain": 1, "Italy": 1, "Netherlands": 1, "Belgium": 1, "Austria": 1, "Switzerland": 1, "Poland": 1,
	"Denmark": 1, "Norway": 1, "Sweden": 1, "Czech Republic": 1, "Hungary": 1, "Finland": 2, "Greece": 2, "Israel": 2, "Ukraine": 2, "Romania": 2,
	"Turkey": 3, "Russia": 3, "Pakistan": 5, "India": 5.5, "Thailand": 7, "Vietnam": 7, "Indonesia": 7,
	"China": 8, "Hong Kong": 8, "Taiwan": 8, "Singapore": 8, "Malaysia": 8, "Philippines": 8,
	"Japan": 9, "South Korea": 9, "Australia": 10, "New Zealand": 12,
}

// A language spoken in several countries has the clock on which the day ends last.
var languageClocks = map[string]float64{
	"en": -5, "es": -6, "pt": -3, "fr": 1, "de": 1, "it": 1, "nl": 1, "pl": 1, "da": 1, "no": 1, "nb": 1, "sv": 1, "cs": 1, "hu": 1,
	"fi": 2, "el": 2, "he": 2, "uk": 2, "ro": 2, "tr": 3, "ru": 3, "hi": 5.5, "ta": 5.5, "te": 5.5, "ml": 5.5, "th": 7, "vi": 7, "id": 7,
	"zh": 8, "cn": 8, "tl": 8, "ja": 9, "ko": 9,
}

// Judge says for each copy whether it shows that the episode is out. Names have
// been compared before. Whether this server can have a copy and the owner's profile
// wants it is asked elsewhere.
func (rule EpisodeRule) Judge(ep *core.Title, facts EpisodeFacts, copies []FilmCopy, now time.Time) FilmJudgement {
	out := FilmJudgement{Reason: "no real copy", Copies: make([]CopyJudgement, len(copies))}
	day := EpisodeDayFor(ep, facts)
	// A pack of a season that is still running misses the episodes to come.
	seasonOut := !facts.SeasonEnd.IsZero() && !listedDay(facts.SeasonEnd, facts.Countries, ep.Language).Start.After(day.End)
	seasonStart := day.Start
	if seasonOut && !day.Shown {
		if last := listedDay(facts.SeasonEnd, facts.Countries, ep.Language); last.Start.After(seasonStart) {
			seasonStart = last.Start
		}
	}
	groups := map[string]bool{}
	for _, c := range copies {
		if group := strings.ToLower(ReleaseGroup(c.Release)); group != "" && !isPack(c.Release) {
			groups[group] = true
		}
	}
	for i, c := range copies {
		if rule.ofAnOldSeries(ep, day, c) {
			out.Copies[i] = CopyJudgement{CopyDoubted, UnnamedTooSoon}
			continue
		}
		reason, real := rule.judge(c, day, seasonOut, seasonStart, len(groups), now)
		use := CopyPlays
		if !real {
			use = CopyDoubted
			if settled := rule.settledAt(day, c.Posted); !settled.IsZero() && !now.Before(settled) {
				use, reason = CopyBehind, "out for long by now"
			}
		}
		out.Copies[i] = CopyJudgement{use, reason}
		if use.Shows() && !out.Show {
			out.Show, out.Reason = true, reason
		}
	}
	return out
}

func (rule EpisodeRule) judge(c FilmCopy, day EpisodeDay, seasonOut bool, seasonStart time.Time, groups int, now time.Time) (string, bool) {
	r := c.Release
	if r.GrantedLocalFile() || r.OwnerMatch {
		return "the owner's own file", true
	}
	group, service := ReleaseGroup(r) != "", releaseparse.NamesHomeService(r.Name, r.Info.Group)
	marked := group || service
	// Several sources say so, or one says who made it and where it is from.
	sure := marked && (group && service || groups > 1)
	posted := c.Posted
	timed := !posted.IsZero() && !posted.After(now)
	if !timed {
		posted = now // it is here now, and nobody says since when
	}
	begun := !day.Start.IsZero() && !posted.Before(day.Start)
	over := !day.End.IsZero() && !now.Before(day.End)
	if isPack(r) {
		// A pack holds what was out when it was made. While the season still runs it
		// says nothing about an episode before that one's day is over.
		switch {
		case marked && begun && seasonOut && !posted.Before(seasonStart):
			return "the whole season is out", true
		case begun && over:
			return "posted after the episode was out", true
		}
		return PostedBeforeBroadcast, false
	}
	switch {
	case marked && (day.Start.IsZero() || day.Shown || begun):
		return "names who made it", true
	case marked && timed && (sure || !posted.Before(day.Start.Add(-rule.Lead))):
		return "names who made it", true
	case begun && over:
		return "posted after the episode was out", true
	case !marked && !begun:
		return UnnamedTooSoon, false
	}
	return PostedBeforeBroadcast, false
}

// ofAnOldSeries reports a copy that is too old for the episode. It never counts, unless
// its ID or its year is this series'.
func (rule EpisodeRule) ofAnOldSeries(ep *core.Title, day EpisodeDay, c FilmCopy) bool {
	if c.Posted.IsZero() || day.Start.IsZero() || !c.Posted.Before(day.Start.Add(-rule.Oldest)) || c.Release.GrantedLocalFile() || c.Release.OwnerMatch {
		return false
	}
	same, _ := releaseparse.CompareTitleIDs(c.Release.ReportedTitleIDs(), ep.ShowIDs)
	return !same && (c.Release.Info.Year == 0 || c.Release.Info.Year != ep.ShowYear)
}

// settledAt is when an episode's copies count whatever they are: a series can have
// been out elsewhere long before its listed day.
func (rule EpisodeRule) settledAt(day EpisodeDay, posted time.Time) time.Time {
	if !day.End.IsZero() {
		return day.End.Add(rule.Settled)
	}
	if posted.IsZero() {
		return time.Time{}
	}
	return posted.Add(rule.Settled)
}

// Recheck is when a doubted copy can count without anything new becoming known.
func (rule EpisodeRule) Recheck(ep *core.Title, facts EpisodeFacts, posted, now time.Time) time.Time {
	day := EpisodeDayFor(ep, facts)
	next := rule.settledAt(day, posted)
	if posted.IsZero() || !posted.Before(day.Start) {
		// The day's beginning is enough for a copy that names somebody.
		for _, at := range []time.Time{day.End, day.Start} {
			if at.After(now) {
				next = at
			}
		}
	}
	if tomorrow := now.Add(24 * time.Hour); next.IsZero() || !next.After(now) || next.After(tomorrow) {
		return tomorrow // a second group may have come, or the date moved
	}
	return next
}

func isPack(r core.Release) bool {
	return r.Info.FullSeason || len(r.Info.Seasons) > 1 || len(r.Info.Episodes) > 3
}

// ReleaseGroup is the group that a copy names, or empty when something else stands
// in its place.
func ReleaseGroup(r core.Release) string {
	group := r.Info.Group
	if group == "" && r.Info.Title == "" {
		group = releaseparse.Parse(r.Name).Group
	}
	group = strings.Trim(group, " []()")
	letters := strings.ContainsFunc(group, func(char rune) bool { return char > '9' })
	if len(group) < 2 || !letters || strings.ContainsAny(group, ". /@") || notGroups[strings.ToUpper(group)] {
		return ""
	}
	if info := releaseparse.Parse("Title.S01E01." + group); info.Height != 0 || info.Source != core.SourceUnknown || len(info.Languages) > 0 {
		return ""
	}
	return group
}

var notGroups = map[string]bool{
	"NOGRP": true, "NOGROUP": true, "NO": true, "GRP": true, "GROUP": true, "UNKNOWN": true, "NONE": true, "NA": true, "ANONYMOUS": true, "TV": true,
	"MKV": true, "MP4": true, "AVI": true, "X264": true, "H264": true, "X265": true, "H265": true, "HEVC": true, "AVC": true, "AV1": true, "XVID": true,
	"AAC": true, "AC3": true, "EAC3": true, "DDP": true, "ATMOS": true, "HDR": true, "HDR10": true, "SDR": true, "DV": true, "10BIT": true,
	"DL": true, "RIP": true, "REPACK": true, "PROPER": true, "MULTI": true, "DUAL": true, "DUBBED": true, "SUBBED": true, "SUBS": true, "HD": true, "UHD": true, "4K": true,
	"SAMPLE": true, "OBFUSCATED": true, "SCRAMBLED": true, "POSTBOT": true, "XPOST": true, "RARTV": true, "EZTV": true, "TGX": true,
}
