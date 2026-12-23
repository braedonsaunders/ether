package match

import (
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// The proof a season's torrent is bound by, for the episode of its job and for
// every other one: it was ranked for the episode, the file choice takes one file
// (choose, which knows the episode's other numbers), and that file is not named
// as another show's (anotherShow). A file that says only its number is good.
// namesEpisode asks for more, of a torrent nobody chose for its title.

// another reports whether the file choice for t takes another show's file from
// the torrent of a season's job. Every other job goes by the choice alone.
func (p *pass) another(t *core.Title, r core.Release, files []debrid.KeepFile) bool {
	if p.job.Kind != keep.JobSeason {
		return false
	}
	f, _, ok := choose(t, r, files)
	return ok && anotherShow(f.Path, t, r, files)
}

var (
	reGroupName = regexp.MustCompile(`^(?:\s*[\[(][^\])]*[\])])+`)
	// The first word of a season or an episode, or a number after a dash.
	reNumberName = regexp.MustCompile(`(?i)(?:^|[^\pL\pN])(?:S\d+[ ._-]*E\d|\d{1,2}x\d{1,3}(?:$|[^\pL\pN])|(?:S|E|EP|Seasons?|Episodes?)[ ._-]*\d)|\s-\s*\d{1,4}(?:v\d)?(?:$|[^\pL\pN])`)
)

// showNamed is the show a file's own name says before its number, "" when it
// says none.
func showNamed(file string) string {
	name := path.Base(strings.ReplaceAll(file, "\\", "/"))
	name = name[len(reGroupName.FindString(name)):]
	at := reNumberName.FindStringIndex(name)
	if at == nil || strings.IndexFunc(name[:at[0]], unicode.IsLetter) < 0 {
		return ""
	}
	words := strings.FieldsFunc(name[:at[0]], func(r rune) bool { return strings.ContainsRune(" ._-()[]", r) })
	if last := len(words) - 1; last > 0 && reYear.MatchString(words[last]) {
		words = words[:last]
	}
	return strings.Join(words, " ")
}

// anotherShow reports whether file is named as another show's: by a name that is
// neither the release's nor one the catalogue knows, while another file of the
// torrent has a different one. A torrent whose files all have one unknown name
// has the show's under a name nobody listed.
func anotherShow(file string, t *core.Title, r core.Release, files []debrid.KeepFile) bool {
	name := showNamed(file)
	if name == "" {
		return false
	}
	known := []string{releaseparse.Parse(r.Name).Title, showNamed(r.Name), t.ShowTitle, t.ShowOriginalTitle, t.ShowEnglishTitle, t.SeasonTitle}
	known = append(known, t.ShowAlternativeTitles...)
	if r.Target != nil {
		known = append(known, r.Target.ShowTitles...)
	}
	is := func(name string) func(string) bool {
		return func(title string) bool { return title != "" && releaseparse.TitlesMatch(name, title) }
	}
	return !slices.ContainsFunc(known, is(name)) && slices.ContainsFunc(files, func(f debrid.KeepFile) bool {
		other := showNamed(f.Path)
		return other != "" && !is(name)(other)
	})
}
