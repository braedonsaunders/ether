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
	more, cyrillic, hangul, german bool
	dual, aka                      []*titleRead // the parts of a double name
	subtitled, credited            *titleRead   // without an alternate title behind it, or a person's name before it

	latin    [2]*titleRead // from Russian; the second one writes yo as e
	roman    *titleRead    // from Hangul
	noUmlaut *titleRead    // Muenchen for München
	unRoman  bool          // which leaves letters of it that are no syllables
	// initials has those of the subtitle in its place; nil when there is none for it.
	initials     *titleRead
	initialsMade bool

	article, letters string // leadingArticle
	articleRead      bool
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
	t.german = strings.ContainsAny(t.raw, germanLetters)
	// Tracker dual titles pair a non-Latin original (Cyrillic/Hangul/CJK) with
	// a Latin title. Keep slashes in ordinary titles ("Face / Off") meaningful.
	if strings.Contains(t.raw, " / ") && strings.ContainsFunc(t.raw, func(r rune) bool {
		return unicode.In(r, unicode.Cyrillic, unicode.Hangul, unicode.Han, unicode.Hiragana, unicode.Katakana)
	}) && strings.ContainsFunc(t.raw, func(r rune) bool { return unicode.In(r, unicode.Latin) }) {
		t.dual = readTitles(strings.Split(t.raw, " / "))
	}
	if names := splitNormalAKA(t.norm); len(names) > 0 {
		names[0] = withArticleOf(t.raw, names[0])
		t.aka = readTitles(names)
	}
	if stem := subtitlePrefix(t.raw); stem != "" {
		t.subtitled = readTitle(stem)
	}
	if stem := possessiveCreditStem(t.raw); stem != "" {
		t.credited = readTitle(stem)
	}
	t.more = t.cyrillic || t.hangul || t.german || t.dual != nil || t.aka != nil || t.subtitled != nil || t.credited != nil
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

// withoutUmlauts is the title as a German release writes it, itself when it has none.
func (t *titleRead) withoutUmlauts() *titleRead {
	if !t.german {
		return t
	}
	if t.noUmlaut == nil {
		t.noUmlaut = readTitle(germanSpelling.Replace(t.raw))
	}
	return t.noUmlaut
}

// matches is TitlesMatch.
func (t *titleRead) matches(o *titleRead) bool { return t.compare(o, nil) }

// compare is MatchTitles. A title can have several names: written, if it is asked for, is
// set where one matches with its article, and one that matches without is not the last that
// is looked at then.
func (t *titleRead) compare(o *titleRead, written *bool) bool {
	if t.norm == "" || o.norm == "" {
		return false
	}
	if t.norm == o.norm {
		return t.same(o, written)
	}
	t.fill()
	o.fill()
	// Titles that differ only in how words are joined are the same title:
	// K-Pop/KPop, Spider-Man/Spiderman, X-Men/XMen, WALL-E/WALLE, and an
	// apostrophe written as a dot (JoJo.s/JoJo's). Different words, extra
	// words and sequel numbers still differ once spaces are removed.
	if t.canon != "" && t.canon == o.canon || len(t.joined) >= 3 && t.joined == o.joined {
		return t.same(o, written)
	}
	t.fillMore()
	o.fillMore()
	more := t.more || o.more
	if more && t.matchesName(o, written) {
		return true
	}
	// Regional suffix ("The Office US" vs "The Office", "Ghosts (UK)" vs "Ghosts").
	if t.region != "" && t.region == o.canon || o.region != "" && o.region == t.canon {
		return t.same(o, written)
	}
	return more && t.matchesStem(o, written)
}

// same is for two titles that match as they are.
func (t *titleRead) same(o *titleRead, written *bool) bool {
	if written != nil && t.sameArticle(o) {
		*written = true
	}
	return true
}

// sameArticle reports whether two titles that match begin with the same article, or
// both with none. The initials of "L.A. Confidential" are none, however they are
// written.
func (t *titleRead) sameArticle(o *titleRead) bool {
	for _, title := range []*titleRead{t, o} {
		if !title.articleRead {
			title.articleRead = true
			title.article, title.letters = leadingArticle(title.raw)
		}
	}
	return t.article == o.article && t.letters == "" && o.letters == "" ||
		t.letters != "" && (t.letters == o.letters || t.letters == o.article) || o.letters != "" && o.letters == t.article
}

// pairs compares pairs of names until one settles it, which is the first that matches, or
// with written the first that matches with its article.
type pairs struct {
	written *bool
	found   bool
}

func (p *pairs) settles(a, b *titleRead) bool {
	p.found = a.compare(b, p.written) || p.found
	return p.found && (p.written == nil || *p.written)
}

// matchesName compares what the titles are called in Latin letters, and each name of those
// that have several.
func (t *titleRead) matchesName(o *titleRead, written *bool) bool {
	is := pairs{written: written}
	// Also compare German spellings such as Muenchen alongside Munchen.
	if (t.german || o.german) && is.settles(t.withoutUmlauts(), o.withoutUmlauts()) {
		return true
	}
	// Compare exact romanisations without relaxing sequel or word identity.
	if t.cyrillic || o.cyrillic {
		rt, ro := t.fromRussian(false), o.fromRussian(false)
		if is.settles(rt, ro) {
			return true
		}
		if yt, yo := t.fromRussian(true), o.fromRussian(true); (yt != rt || yo != ro) && is.settles(yt, yo) {
			return true
		}
	}
	if t.hangul || o.hangul {
		rt, ro := t.fromHangul(), o.fromHangul()
		if !t.unRoman && !o.unRoman && is.settles(rt, ro) {
			return true
		}
	}
	// The parts of a dual title, and AKA dual-title releases
	// ("Le.Samourai.AKA.The.Godson.1967").
	for _, side := range [][2]*titleRead{{t, o}, {o, t}} {
		for _, names := range [][]*titleRead{side[0].dual, side[0].aka} {
			if slices.ContainsFunc(names, func(name *titleRead) bool { return is.settles(name, side[1]) }) {
				return true
			}
		}
	}
	return is.found
}

// matchesStem compares the titles without what one of them has beyond the other.
func (t *titleRead) matchesStem(o *titleRead, written *bool) bool {
	is := pairs{written: written}
	// Explicit subtitle prefix ("Master and Commander: The Far Side of the World"
	// vs scene release "Master.and.Commander.2003").
	if t.subtitled != nil && o.subtitled == nil && is.settles(t.subtitled, o) || o.subtitled != nil && t.subtitled == nil && is.settles(t, o.subtitled) {
		return true
	}
	// A presenter's or creator's possessive credit that the release name
	// leaves out ("Seol Min-seok's Naked World History" vs
	// "Naked.World.History.E150", "설민석의 벌거벗은 세계사" vs "벌거벗은 세계사").
	return t.credited != nil && is.settles(t.credited, o) || o.credited != nil && is.settles(t, o.credited) || is.found
}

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
