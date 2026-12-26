package releasepolicy

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// CopyUse is what a copy of a film is good for.
type CopyUse string

const (
	CopyPlays   CopyUse = "play"    // real; it also shows the film
	CopyBehind  CopyUse = "behind"  // counts as real by now, behind better ones
	CopyDoubted CopyUse = "last"    // plays only when picked by hand or pinned
	CopyRefused CopyUse = "refuse"  // another film, or nobody could have it then
	CopyCinema  CopyUse = "profile" // recorded in a cinema: plays if the owner's profile allows it
)

const (
	// AnotherFilm is the reason of a copy whose name is not the film's.
	AnotherFilm = "another film"
	// TooSoon is the reason of a copy from the film's first days in cinemas.
	TooSoon = "posted too soon after the cinema start"
	// SharedName is the reason of a copy that fits another film of this name as well.
	SharedName = "another film has the same name"
)

// Shows reports that a copy like this shows that the film can be watched at home.
func (u CopyUse) Shows() bool { return u == CopyPlays || u == CopyBehind }

// FilmCopy is a copy of a film with what is known about it.
type FilmCopy struct {
	Release core.Release
	Posted  time.Time       // zero = unknown
	Media   *core.MediaInfo // read from the file itself; nil = not read
	Fits    bool            // the caller knows already that it is this film
	// NoOtherFilm tells that the catalogue was asked and knows no other film of the
	// copy's name and year, so that NearlyFits is enough.
	NoOtherFilm bool
}

// CopyJudgement says what one copy is good for and why.
type CopyJudgement struct {
	Use    CopyUse
	Reason string
}

// FilmJudgement says whether the copies show that a film can be watched at home.
type FilmJudgement struct {
	Show   bool
	Reason string
	Copies []CopyJudgement
}

// FilmRule holds the two measured numbers of the judgement.
type FilmRule struct {
	// Early is how long after its cinema start a copy named "web" is most
	// likely a filmed screen.
	Early time.Duration
	// Apart is how far apart two groups post when they have it from two sources.
	Apart time.Duration
	// NoDatesNoCinema takes a film for which TMDB lists no cinema release for one
	// that never was in cinemas, also when it lists nothing else.
	NoDatesNoCinema bool
}

// DefaultFilmRule: no film comes home regularly within two weeks, and what is made
// from one filmed screen follows within hours.
var DefaultFilmRule = FilmRule{Early: 14 * 24 * time.Hour, Apart: 12 * time.Hour}

// Judge reads from a film's dates and copies whether it can be watched at home. It
// decides by names, posting times and what was read from the files. Whether this
// server can have a copy and the owner's profile wants it is asked elsewhere.
func (rule FilmRule) Judge(t *core.Title, copies []FilmCopy, now time.Time) FilmJudgement {
	return rule.JudgeAmong(t, nil, copies, now)
}

// JudgeAmong also knows the other films of the same name and nearly the same year. A
// copy that is more likely another film's, or could be either's, doesn't show this one.
func (rule FilmRule) JudgeAmong(t *core.Title, namesakes []core.Title, copies []FilmCopy, now time.Time) FilmJudgement {
	out := FilmJudgement{Reason: "no real copy", Copies: make([]CopyJudgement, len(copies))}
	p := MoviePublicationFor(t, now)
	facts := make([]copyFacts, len(copies))
	for i, c := range copies {
		facts[i] = p.copyFacts(t, c)
		facts[i].unsure = facts[i].refused == "" && !facts[i].own && !belongsTo(t, namesakes, c, now)
	}
	// The same release posted again counts from its first time.
	first := map[string]time.Time{}
	for _, f := range facts {
		if at := first[f.name]; !f.posted.IsZero() && (at.IsZero() || f.posted.Before(at)) {
			first[f.name] = f.posted
		}
	}
	early := p.Start.Add(rule.Early)
	apart := rule.Apart
	if p.OnlyAtHome || rule.NoDatesNoCinema && p.NeverInCinemas {
		early, apart = time.Time{}, 0
	}
	for i := range facts {
		facts[i].posted = first[facts[i].name]
		facts[i].early = facts[i].posted.IsZero() || facts[i].posted.Before(early)
	}
	groups, services := independent(facts, apart), serviceGroups(facts)
	for i, f := range facts {
		use, reason := p.judge(f, groups, services)
		if f.cinemaFile && use.Shows() && !f.own {
			// It may play once the film is out, and shows it at no time.
			use, reason = CopyCinema, "made from a cinema's file"
		}
		out.Copies[i] = CopyJudgement{use, reason}
		if use.Shows() && !out.Show {
			out.Show, out.Reason = true, reason
		}
	}
	return out
}

// copyFacts is what the rules read from one copy.
type copyFacts struct {
	refused          string
	own              bool // the owner's own file
	home, cinema     bool // named as made from a home release, or in a cinema
	cinemaFile       bool // made from the file that cinemas get
	service, burned  bool // names a streaming service, or burned-in subtitles
	unsure           bool // may be another film of the same name
	looksRight, lies bool // the file fits the film and its name, or can't be it
	early            bool // posted in the first days in cinemas, or nobody knows when
	posted           time.Time
	size             int64
	name, group      string
}

func (p MoviePublication) copyFacts(t *core.Title, c FilmCopy) copyFacts {
	r := c.Release
	info := r.Info
	if info.Title == "" || info.Source == core.SourceUnknown {
		info = releaseparse.Parse(r.Name)
	}
	f := copyFacts{
		own: r.GrantedLocalFile(), posted: c.Posted, size: r.Size,
		name: strings.Join(releaseparse.Tokens(r.Name), " "), group: strings.ToLower(info.Group),
		cinemaFile: fromCinemaFile(r.Name), home: IsHomeVideoSource(info.Source), cinema: info.Source == core.SourceCam,
		service: releaseparse.NamesHomeService(r.Name, info.Group), burned: info.HardSubbed || releaseparse.HardSubbed(r.Name),
	}
	switch {
	case f.own:
	case !c.Fits && !fitsFilm(t, r, info) && !(c.NoOtherFilm && p.takesName(NearlyFits(t, r))):
		f.refused = AnotherFilm
	case !p.DoubtOver && !p.ScreeningCutoff.IsZero() && !c.Posted.IsZero() && c.Posted.Before(p.ScreeningCutoff):
		f.refused = PostedBeforeScreening
	}
	f.looksRight, f.lies = lookAt(t, info, c.Media)
	return f
}

// FitsFilm reports a release whose name and year are the film's.
func FitsFilm(t *core.Title, r core.Release) bool {
	info := r.Info
	if info.Title == "" {
		info = releaseparse.Parse(r.Name)
	}
	return fitsFilm(t, r, info)
}

// takesName reports whether a name that fits in this way is enough: a loose one only
// in the film's first year.
func (p MoviePublication) takesName(fit NameFit) bool {
	return fit == NameSpelled || fit == NameLoose && p.FirstYear
}

func fitsFilm(t *core.Title, r core.Release, info core.ReleaseInfo) bool {
	if r.OwnerMatch {
		return true
	}
	if matched, conflict := releaseparse.CompareTitleIDs(r.ReportedTitleIDs(), t.IDs); matched || conflict {
		return matched
	}
	names := filmNames(t)
	return aFilm(r, info, names) && releaseparse.YearMatches(info.Year, t.Year) && nameFits(info.Title, names)
}

func aFilm(r core.Release, info core.ReleaseInfo, names []string) bool {
	return len(info.Seasons) == 0 && len(info.Episodes) == 0 && !releaseparse.IsNonVideoRelease(r.Name, r.FileName, names...)
}

func filmNames(t *core.Title) []string {
	return slices.DeleteFunc(append([]string{t.Title, t.OriginalTitle, t.EnglishTitle}, t.AlternativeTitles...), func(name string) bool { return name == "" })
}

// nameFits compares a release's title, with or without the language behind it.
func nameFits(title string, names []string) bool {
	short, _ := releaseparse.StripTrailingLanguage(title)
	return slices.ContainsFunc(names, func(name string) bool {
		return releaseparse.TitlesMatch(title, name) || releaseparse.TitlesMatch(short, name)
	})
}

// NameFit is how a release that isn't exactly the film's can still be its.
type NameFit int

const (
	NameOther   NameFit = iota // another film's
	NameSpelled                // the film's name with an edition behind it, or without "&" or an apostrophe
	NameLoose                  // only when its name or its year is taken less exactly
)

// NearlyFits says how a release that FitsFilm refuses can be the film's: by the same
// words, written without "&" or an apostrophe or with an edition before the year, or,
// as release groups and festivals write a new film, with a name or a year that fits
// only loosely, never both: another year needs the exact name, with nothing taken off.
// The caller must know that no other film has one of NamesToAsk and the release's year.
func NearlyFits(t *core.Title, r core.Release) NameFit {
	info := r.Info
	if info.Title == "" {
		info = releaseparse.Parse(r.Name)
	}
	names := filmNames(t)
	if _, conflict := releaseparse.CompareTitleIDs(r.ReportedTitleIDs(), t.IDs); conflict || info.Year == 0 || fitsFilm(t, r, info) || !aFilm(r, info, names) {
		return NameOther
	}
	switch year := releaseparse.YearMatches(info.Year, t.Year); {
	case year && len(spelledNames(info, names)) > 0:
		return NameSpelled
	case releaseparse.TitleMatchesAny(info, t.Title, names) && yearNearby(t, info),
		year && slices.ContainsFunc(names, func(name string) bool { return releaseparse.FilmTitleWithin(info.Title, name) }):
		return NameLoose
	}
	return NameOther
}

// spelledNames returns the film's names that a release's title is, written in another
// way.
func spelledNames(info core.ReleaseInfo, names []string) []string {
	titles := releaseparse.FilmTitles(info.Title)
	return slices.DeleteFunc(slices.Clone(names), func(name string) bool {
		return !slices.ContainsFunc(titles, func(title string) bool {
			return nameFits(title, []string{name}) || releaseparse.SameFilmWords(title, name)
		})
	})
}

// NamesToAsk returns the names under which another film can be the one that a release
// NearlyFits: the release's title, its shorter forms and the film's own names in it.
func NamesToAsk(t *core.Title, r core.Release) []string {
	info := r.Info
	if info.Title == "" {
		info = releaseparse.Parse(r.Name)
	}
	names := filmNames(t)
	asked := append(releaseparse.FilmTitles(info.Title), spelledNames(info, names)...)
	for _, name := range names {
		if releaseparse.FilmTitleWithin(info.Title, name) {
			asked = append(asked, name)
		}
	}
	slices.Sort(asked)
	return slices.Compact(asked)
}

// yearNearby compares years. Festivals and other countries can be years apart, so for
// a name of three words or more, or a year in which the film was released somewhere,
// up to three years can be the same film.
func yearNearby(t *core.Title, info core.ReleaseInfo) bool {
	if releaseparse.YearMatches(info.Year, t.Year) {
		return true
	}
	if apart := info.Year - t.Year; apart < -3 || apart > 3 {
		return false
	}
	for _, day := range []time.Time{t.FirstPublicScreening, t.CinemaReleased, t.Released, t.HomeVideoReleased} {
		if !day.IsZero() && day.Year() == info.Year {
			return true
		}
	}
	return len(releaseparse.Tokens(info.Title)) >= 3
}

// fromCinemaFile reports a DCPRip, made from the file that cinemas get.
func fromCinemaFile(name string) bool {
	words := releaseparse.Tokens(name)
	for i, word := range words {
		if word == "dcprip" || word == "dcp" && i+1 < len(words) && words[i+1] == "rip" {
			return true
		}
	}
	return false
}

// lookAt compares a file with the film and with the copy's name. A filmed screen
// has the film's length too, so a fitting file alone doesn't prove a home release.
func lookAt(t *core.Title, info core.ReleaseInfo, media *core.MediaInfo) (right, lies bool) {
	if media == nil || media.Estimated || media.DurationEstimated || media.Duration <= 0 || t.Runtime <= 0 || media.Video() == nil {
		return false, false
	}
	short := t.Runtime - media.Duration
	if short > max(8*time.Minute, t.Runtime*30/100) {
		return false, true
	}
	v := media.Video()
	return short.Abs() <= max(8*time.Minute, t.Runtime/10) && core.ResolutionTier(v.Width, v.Height) >= info.ResolutionTier(), false
}

// independent counts the groups that have a home copy from different sources, as
// far as posting times and sizes tell.
func independent(facts []copyFacts, apart time.Duration) int {
	type group struct {
		first   time.Time
		service bool
		sizes   []int64
	}
	groups := map[string]*group{}
	for _, f := range facts {
		if f.refused != "" || f.own || f.unsure || !f.home || f.lies || f.early || f.group == "" {
			continue
		}
		g := groups[f.group]
		if g == nil {
			g = &group{first: f.posted}
			groups[f.group] = g
		}
		if f.posted.Before(g.first) {
			g.first = f.posted
		}
		g.service = g.service || f.service
		if f.size > 0 {
			g.sizes = append(g.sizes, f.size)
		}
	}
	names := make([]string, 0, len(groups))
	for name := range groups {
		names = append(names, name)
	}
	slices.SortFunc(names, func(a, b string) int {
		return cmp.Or(groups[a].first.Compare(groups[b].first), strings.Compare(a, b))
	})
	count := 0
	var last time.Time
	sizes := map[int64]bool{}
	for _, name := range names {
		g := groups[name]
		if !slices.ContainsFunc(g.sizes, func(size int64) bool { return sizes[size] }) &&
			(count == 0 || g.service || g.first.Sub(last) >= apart) {
			count, last = count+1, g.first
		}
		for _, size := range g.sizes {
			sizes[size] = true
		}
	}
	return count
}

// serviceGroups counts the groups whose copies name a streaming service.
func serviceGroups(facts []copyFacts) int {
	groups, sizes := map[string]bool{}, map[int64]bool{}
	for _, f := range facts {
		if f.refused == "" && !f.own && !f.unsure && f.home && f.service && !f.lies && f.group != "" && !f.posted.IsZero() && !groups[f.group] && !sizes[f.size] {
			groups[f.group] = true
			if f.size > 0 {
				sizes[f.size] = true
			}
		}
	}
	return len(groups)
}

func (p MoviePublication) judge(f copyFacts, groups, services int) (CopyUse, string) {
	switch {
	case f.own:
		return CopyPlays, "the owner's own file"
	case f.refused != "":
		return CopyRefused, f.refused
	case f.cinema:
		return CopyCinema, "recorded in a cinema"
	case f.unsure:
		return CopyDoubted, SharedName
	case p.Start.IsZero() && p.HomeCutoff.IsZero():
		return CopyPlays, "the film has no dates to judge it by"
	case f.lies:
		return CopyRefused, PostedBeforeHomeRelease
	case p.OutAtHome && (f.posted.IsZero() || !f.posted.Before(p.HomeCutoff)):
		return CopyPlays, "out at home"
	case f.home && !f.posted.IsZero() && !p.Start.IsZero() && !f.posted.Before(p.Start.Add(recentCinemaWindow)):
		return CopyPlays, "posted a month after the cinema start"
	case f.home && !f.posted.IsZero() && f.service && services > 1:
		return CopyPlays, "two groups have it from a streaming service"
	case f.home && !f.early && f.service:
		return CopyPlays, "names a streaming service"
	case f.home && !f.early && f.burned:
		return CopyPlays, "a home release of another country"
	case f.home && !f.early && groups > 1:
		return CopyPlays, "independent groups have it"
	case f.home && !f.early && f.looksRight:
		return CopyPlays, "the file fits the film and its name"
	case p.DoubtOver, p.LateSettled && (!f.early || f.posted.IsZero() || f.home && f.service):
		return CopyBehind, "out for long by now"
	case f.early && !f.posted.IsZero() && f.home && f.service:
		// TMDB doesn't know every shop. This shows no film, but a film that is shown
		// keeps its place for it and plays it.
		return CopyDoubted, "the only copy from a streaming service"
	case f.early && !f.posted.IsZero():
		return CopyDoubted, TooSoon
	case !f.home:
		return CopyDoubted, "names no source"
	case f.posted.IsZero():
		return CopyDoubted, "nobody knows when it was posted"
	}
	return CopyDoubted, "the only copy of its kind"
}

// RecordedInCinema reports a copy that says it was recorded in a cinema or made from
// the file that cinemas get.
func RecordedInCinema(r core.Release) bool {
	return fromCinemaFile(r.Name) || r.Info.Source == core.SourceCam || releaseparse.Parse(r.Name).Source == core.SourceCam
}

// FromAService reports a copy with exactly the film's name that names the streaming
// service it was taken from, and that wasn't posted before the film was shown anywhere.
// Filmed screens are called WEB, but not after a service.
func FromAService(t *core.Title, r core.Release, now time.Time) bool {
	p, posted := MoviePublicationFor(t, now), PostedAt(r)
	shown := p.ScreeningCutoff
	if shown.IsZero() && !p.Start.IsZero() {
		shown = p.Start.Add(-moviePublicationGrace)
	}
	return !RecordedInCinema(r) && FitsFilm(t, r) && NamesHomeSource(r) && (posted.IsZero() || !posted.Before(shown)) &&
		releaseparse.NamesHomeService(r.Name, releaseparse.Parse(r.Name).Group)
}

// SpeaksAgainstShown reports a copy that can't be why viewers see a film: recorded in a
// cinema or posted in the film's first weeks there. A name, a year or a time that
// can't be placed says only that Ether doesn't know, and one FromAService doesn't speak
// against the film either.
func (rule FilmRule) SpeaksAgainstShown(t *core.Title, r core.Release, now time.Time) bool {
	if r.GrantedLocalFile() {
		return false
	}
	if RecordedInCinema(r) {
		return true
	}
	if FromAService(t, r, now) {
		return false
	}
	p, posted := MoviePublicationFor(t, now), PostedAt(r)
	if posted.IsZero() || p.Start.IsZero() || !p.HomeCutoff.IsZero() && !posted.Before(p.HomeCutoff) {
		return false
	}
	return posted.Before(p.Start.Add(rule.Early))
}
