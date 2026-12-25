package releaseparse

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// SaidBy are the ways in which the name of a release can say its title. A search asks for
// those that fit what it looks for. Whoever must miss none asks for SaidAnyway.
type SaidBy uint

const (
	SaidTitle        SaidBy = 1 << iota // what Parse read as the title
	SaidLanguage                        // that, with a language behind it
	SaidSeason                          // that, with the number of its season behind it ("Show Name 2")
	SaidSpecial                         // what stands before the label of a special
	SaidPart                            // what stands before the part of a miniseries
	SaidAnime                           // what stands before the number or extra of an anime release
	SaidWithInitials                    // no way of its own: a subtitle can be there by its initials

	SaidAnyway = SaidTitle | SaidLanguage | SaidSeason | SaidSpecial | SaidPart | SaidAnime | SaidWithInitials
)

// Titles are names of titles that releases are compared with, read once for all of them.
// They are not safe for concurrent use.
type Titles []*titleRead

// ReadTitles reads names for Said.Of.
func ReadTitles(names ...string) Titles { return readTitles(names) }

// Said is what the name of a release says its title is, or what several names do, as those
// of the files in one torrent. It is not safe for concurrent use.
type Said struct {
	// Season is the one that is looked for, for SaidSeason. 0 is any.
	Season int

	names []saidName
	by    SaidBy // what reads is of
	reads []*titleRead
}

type saidName struct{ name, title string }

// Add adds a name, and the title that was read from it.
func (s *Said) Add(name, title string) {
	s.names, s.reads = append(s.names, saidName{name, title}), nil
}

// Of reports whether a release is said to be of one of the titles, in one of the ways of by.
// A search and an account clean-up both ask this. Year, season, episode and country are
// not looked at.
func (s *Said) Of(titles Titles, by SaidBy) bool {
	if s.reads == nil || s.by != by {
		s.by, s.reads = by, s.read(by)
	}
	for _, title := range titles {
		for _, read := range s.reads {
			if by&SaidWithInitials != 0 && read.matchesSeries(title) || by&SaidWithInitials == 0 && read.matches(title) {
				return true
			}
		}
	}
	return false
}

func (s *Said) read(by SaidBy) []*titleRead {
	out := []*titleRead{}
	add := func(title string) {
		read := readTitle(title)
		if read.norm == "" {
			return
		}
		read.fillMore()
		if !slices.ContainsFunc(out, func(o *titleRead) bool {
			// Without anything special about them, titles go by norm alone.
			return o.raw == title || o.norm == read.norm && !o.more && !read.more && !strings.Contains(o.raw+title, ":")
		}) {
			out = append(out, read)
		}
	}
	for _, of := range s.names {
		titles := []string{of.title}
		if by&SaidAnime != 0 {
			name, marks := AnimeMarks(of.name)
			for _, at := range marks {
				titles = append(titles, AnimeTitleBefore(name, at))
			}
		}
		for _, title := range titles {
			if by&(SaidTitle|SaidAnime) != 0 {
				add(title)
			}
			if by&SaidLanguage != 0 {
				if stripped, ok := StripTrailingLanguage(title); ok {
					add(stripped)
				}
			}
			if by&SaidSeason != 0 {
				if stripped, ok := StripTrailingSeason(title, s.Season); ok {
					add(stripped)
				}
			}
		}
		if by&SaidSpecial != 0 {
			add(SpecialSeriesTitle(of.name))
		}
		if by&SaidPart != 0 {
			if title, _, ok := MiniseriesPart(of.name); ok {
				add(title)
			}
		}
	}
	return out
}

// StripTrailingSeason removes the number of a season behind a title, that of season or, if
// that is 0, of any from the second one on: "Show Name 2", and "Name2" behind a letter that
// is not ASCII.
func StripTrailingSeason(title string, season int) (string, bool) {
	trimmed := strings.TrimSpace(title)
	if season == 0 {
		season, _ = strconv.Atoi(trimmed[len(strings.TrimRight(trimmed, "0123456789")):])
	}
	if season < 2 {
		return "", false
	}
	base, ok := strings.CutSuffix(trimmed, strconv.Itoa(season))
	if !ok || base == "" {
		return "", false
	}
	lastRune, _ := utf8.DecodeLastRuneInString(base)
	if lastRune == ' ' || lastRune == '-' {
		base = strings.TrimSpace(strings.TrimRight(base, "-"))
		return base, base != ""
	}
	if lastRune >= 128 && unicode.IsLetter(lastRune) {
		return strings.TrimSpace(base), true
	}
	return "", false
}

var (
	animeWidth  = strings.NewReplacer("０", "0", "１", "1", "２", "2", "３", "3", "４", "4", "５", "5", "６", "6", "７", "7", "８", "8", "９", "9", "　", " ", "–", "-", "—", "-", "−", "-")
	animeMarker = regexp.MustCompile(`(?i)(?: +(?:- *|(?:episode|ep)\.? *-? *|\[)|[ ._]s[0-9]{1,3}e[0-9]|[ ._](?:NCOP|NCED|OP|ED|OVA|OAD|SP|SPECIAL|EXTRA|PV|TRAILER|CREDIT(?:LESS)?)(?:[ ._\[-]|[0-9]|$))`)
)

// FoldAnimeWidth writes the wide digits, spaces and dashes of Japanese names as the usual ones.
func FoldAnimeWidth(name string) string { return animeWidth.Replace(name) }

// AnimeMarks finds where the number or extra of an anime release can begin: name is raw
// folded (FoldAnimeWidth), without the group before it and the suffix of a file, and marks
// are places in it.
func AnimeMarks(raw string) (name string, marks []int) {
	if len(raw) > 2048 {
		return "", nil
	}
	name = strings.TrimSpace(FoldAnimeWidth(raw))
	for strings.HasPrefix(name, "[") {
		end := strings.IndexByte(name, ']')
		if end < 0 {
			break
		}
		name = strings.TrimSpace(name[end+1:])
	}
	for _, ext := range []string{".mkv", ".mp4", ".avi", ".webm", ".m4v", ".nzb"} {
		if strings.HasSuffix(strings.ToLower(name), ext) {
			name = name[:len(name)-len(ext)]
			break
		}
	}
	for _, at := range animeMarker.FindAllStringIndex(name, -1) {
		marks = append(marks, at[0])
	}
	return name, marks
}

// AnimeTitleBefore is what stands before one of the marks.
func AnimeTitleBefore(name string, mark int) string {
	return strings.TrimRight(name[:mark], " ._-")
}
