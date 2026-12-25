package releaseparse

import (
	"slices"
	"strings"
	"unicode"
)

// titleRead is a title with what TitlesMatch compares of it, each made once. So one title
// can be compared with very many. Comparing fills it in, also as the other side, and so one
// must stay with one goroutine.
type titleRead struct {
	raw, norm string
	// filled and filledMore: what follows is there. The second part is not needed for most
	// pairs that match.
	filled, filledMore bool

	canon, joined string // the canonical words with a space between, and norm without
	region        string // canon without the country at its end, "" without one

	// more: there is anything of the rest, which few titles have.
	more, cyrillic, hangul bool
	dual, aka              []*titleRead // the parts of a double name
	subtitled, credited    *titleRead   // without an alternate title behind it, or a person's name before it

	latin   [2]*titleRead // from Russian; the second one writes yo as e
	roman   *titleRead    // from Hangul
	unRoman bool          // which leaves letters of it that are no syllables
	// initials has those of the subtitle in its place; nil when there is none for it.
	initials     *titleRead
	initialsMade bool
}

func readTitle(raw string) *titleRead { return &titleRead{raw: raw, norm: NormalizeTitle(raw)} }

func readTitles(raw []string) (out []*titleRead) {
	for _, title := range raw {
		out = append(out, readTitle(title))
	}
	return out
}

const russianLetters = "АБВГДЕЁЖЗИЙКЛМНОПРСТУФХЦЧШЩЪЫЬЭЮЯабвгдеёжзийклмнопрстуфхцчшщъыьэюя"

func (t *titleRead) fill() {
	if t.filled {
		return
	}
	t.filled = true
	words := canonicalTokens(t.norm)
	t.canon, t.joined = strings.Join(words, " "), strings.ReplaceAll(t.norm, " ", "")
	if last := len(words) - 1; last > 0 && regionalSuffixes[words[last]] != "" {
		t.region = strings.Join(words[:last], " ")
	}
}

func (t *titleRead) fillMore() {
	if t.filledMore {
		return
	}
	t.filledMore = true
	t.cyrillic, t.hangul = strings.ContainsAny(t.raw, russianLetters), containsHangul(t.raw)
	// Tracker dual titles pair a non-Latin original (Cyrillic/Hangul/CJK) with
	// a Latin title. Keep slashes in ordinary titles ("Face / Off") meaningful.
	if strings.Contains(t.raw, " / ") && strings.ContainsFunc(t.raw, func(r rune) bool {
		return unicode.In(r, unicode.Cyrillic, unicode.Hangul, unicode.Han, unicode.Hiragana, unicode.Katakana)
	}) && strings.ContainsFunc(t.raw, func(r rune) bool { return unicode.In(r, unicode.Latin) }) {
		t.dual = readTitles(strings.Split(t.raw, " / "))
	}
	t.aka = readTitles(splitNormalAKA(t.norm))
	if stem := subtitlePrefix(t.raw); stem != "" {
		t.subtitled = readTitle(stem)
	}
	if stem := possessiveCreditStem(t.raw); stem != "" {
		t.credited = readTitle(stem)
	}
	t.more = t.cyrillic || t.hangul || t.dual != nil || t.aka != nil || t.subtitled != nil || t.credited != nil
}

// fromRussian is the title in Latin letters, itself when it has no other.
func (t *titleRead) fromRussian(foldYo bool) *titleRead {
	if !t.more {
		return t // only its capitals would go, and nothing of it depends on them
	}
	at := &t.latin[0]
	if foldYo {
		at = &t.latin[1]
	}
	if *at == nil {
		*at = t
		if latin := transliterateRussian(t.raw, foldYo); foldYo && latin == t.fromRussian(false).raw {
			*at = t.latin[0]
		} else if latin != t.raw {
			*at = readTitle(latin)
		}
	}
	return *at
}

func (t *titleRead) fromHangul() *titleRead {
	if !t.hangul {
		return t
	}
	if t.roman == nil {
		t.roman = t
		if roman := transliterateHangul(t.raw); roman != t.raw {
			t.roman = readTitle(roman)
		}
		t.unRoman = containsHangul(t.roman.raw)
	}
	return t.roman
}

// matches is TitlesMatch.
func (t *titleRead) matches(o *titleRead) bool {
	if t.norm == "" || o.norm == "" {
		return false
	}
	if t.norm == o.norm {
		return true
	}
	t.fill()
	o.fill()
	if t.canon != "" && t.canon == o.canon {
		return true
	}
	// Titles that differ only in how words are joined are the same title:
	// K-Pop/KPop, Spider-Man/Spiderman, X-Men/XMen, WALL-E/WALLE, and an
	// apostrophe written as a dot (JoJo.s/JoJo's). Different words, extra
	// words and sequel numbers still differ once spaces are removed.
	if len(t.joined) >= 3 && t.joined == o.joined {
		return true
	}
	// Regional suffix ("The Office US" vs "The Office", "Ghosts (UK)" vs "Ghosts").
	if t.region != "" && t.region == o.canon || o.region != "" && o.region == t.canon {
		return true
	}
	t.fillMore()
	o.fillMore()
	return (t.more || o.more) && t.matchesMore(o)
}

func (t *titleRead) matchesMore(o *titleRead) bool {
	// Compare exact romanisations without relaxing sequel or word identity.
	if t.cyrillic || o.cyrillic {
		rt, ro := t.fromRussian(false), o.fromRussian(false)
		if rt.matches(ro) {
			return true
		}
		if yt, yo := t.fromRussian(true), o.fromRussian(true); (yt != rt || yo != ro) && yt.matches(yo) {
			return true
		}
	}
	if t.hangul || o.hangul {
		rt, ro := t.fromHangul(), o.fromHangul()
		if !t.unRoman && !o.unRoman && rt.matches(ro) {
			return true
		}
	}
	// The parts of a dual title, and AKA dual-title releases
	// ("Le.Samourai.AKA.The.Godson.1967").
	if slices.ContainsFunc(t.dual, o.matchesPart) || slices.ContainsFunc(o.dual, t.matchesPart) ||
		slices.ContainsFunc(t.aka, o.matchesPart) || slices.ContainsFunc(o.aka, t.matches) {
		return true
	}
	// Explicit subtitle prefix ("Master and Commander: The Far Side of the World"
	// vs scene release "Master.and.Commander.2003").
	if t.subtitled != nil && o.subtitled == nil && t.subtitled.matches(o) || o.subtitled != nil && t.subtitled == nil && t.matches(o.subtitled) {
		return true
	}
	// A presenter's or creator's possessive credit that the release name
	// leaves out ("Seol Min-seok's Naked World History" vs
	// "Naked.World.History.E150", "설민석의 벌거벗은 세계사" vs "벌거벗은 세계사").
	return t.credited != nil && t.credited.matches(o) || o.credited != nil && t.matches(o.credited)
}

func (t *titleRead) matchesPart(part *titleRead) bool { return part.matches(t) }

// matchesSeries is EpisodeSeriesMatches, for the title of a release and the one that is
// looked for.
func (t *titleRead) matchesSeries(want *titleRead) bool {
	if t.matches(want) {
		return true
	}
	if of := want.withInitials(); of != nil && t.matches(of) {
		return true
	}
	of := t.withInitials()
	return of != nil && want.matches(of)
}

func (t *titleRead) withInitials() *titleRead {
	if t.initialsMade {
		return t.initials
	}
	t.initialsMade = true
	stem, subtitle, ok := strings.Cut(t.raw, ":")
	if !ok {
		return nil
	}
	words := strings.Fields(NormalizeTitle(subtitle))
	if len(words) < 3 {
		return nil
	}
	var initials strings.Builder
	for _, word := range words {
		if word[0] < 'a' || word[0] > 'z' {
			return nil
		}
		initials.WriteByte(word[0])
	}
	t.initials = readTitle(stem + " " + initials.String())
	return t.initials
}
