package debrid

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// errKeepOtherShow: the file Keep's chooser took lies in another show's folder.
var errKeepOtherShow = fmt.Errorf("debrid: the file is in the folder of another show: %w", errKeepNotChosen)

// KeepOtherShow reports that KeepChoose refused the one file there is for the title,
// because it lies in another show's folder. No other account has it otherwise.
func KeepOtherShow(err error) bool { return errors.Is(err, errKeepOtherShow) }

var (
	reGroupName = regexp.MustCompile(`^(?:\s*[\[(][^\])]*[\])])+`)
	reShowYear  = regexp.MustCompile(`^(?:19|20)\d{2}$`)
	// The first word of a season or an episode, or a number after a dash.
	// "Part 4" is one only if nothing else is.
	rePartName   = regexp.MustCompile(`(?i)(?:^|[^\pL\pN])(?:Part|Pt)[ ._-]*\d`)
	reNumberName = regexp.MustCompile(`(?i)(?:^|[^\pL\pN])(?:S\d+[ ._-]*E\d|\d{1,2}x\d{1,3}(?:$|[^\pL\pN])|(?:S|E|EP|Seasons?|Episodes?)[ ._-]*\d)|\s-\s*\d{1,4}(?:v\d)?(?:$|[^\pL\pN])`)
)

// OtherShow reports whether another show has this title. Nil for a person's pick.
type OtherShow func(show core.RatingKey, title string) bool

// KeepFileShow is the show a file's own name says before its number, "" when it
// says none.
func KeepFileShow(file string) string {
	name := path.Base(strings.ReplaceAll(file, "\\", "/"))
	name = name[len(reGroupName.FindString(name)):]
	at := reNumberName.FindStringIndex(name)
	if at == nil && strings.IndexFunc(name, unicode.IsNumber) != 0 {
		at = rePartName.FindStringIndex(name)
	}
	if at == nil || strings.IndexFunc(name[:at[0]], unicode.IsLetter) < 0 {
		return ""
	}
	words := strings.FieldsFunc(name[:at[0]], func(r rune) bool { return strings.ContainsRune(" ._-()[]", r) })
	if last := len(words) - 1; last > 0 && reShowYear.MatchString(words[last]) {
		words = words[:last]
	}
	return strings.Join(words, " ")
}

// The show's own titles count even when they are just a number. A
// release or a season may also give an alias, or just say "Season 1".
func showNames(rel core.Release, t *core.Title) (listed, known []string) {
	listed = append([]string{t.ShowTitle, t.ShowOriginalTitle, t.ShowEnglishTitle}, t.ShowAlternativeTitles...)
	known = listed
	aliases := []string{releaseparse.Parse(rel.Name).Title, t.SeasonTitle}
	if rel.Target != nil {
		aliases = append(aliases, rel.Target.ShowTitles...)
	}
	for _, name := range aliases {
		if name != "" && !releaseparse.SaysNoTitle(name) {
			known = append(known, name)
		}
	}
	return listed, known
}

func titled(name string, titles []string) bool {
	return slices.ContainsFunc(titles, func(title string) bool {
		return title != "" && releaseparse.TitlesMatch(name, title)
	})
}

// Where two video paths part, one folder must name the wanted show
// and the chosen file's folder must name another show in the catalogue.
func ofAnotherShow(file string, files []File, rel core.Release, t *core.Title, other OtherShow) bool {
	own := foldersOf(file)
	if len(own) == 0 || KeepFileShow(file) != "" {
		return false
	}
	listed, known := showNames(rel, t)
	matches := func(folder string, titles []string) bool {
		return titled(folder, titles) || titled(releaseparse.Parse(folder).Title, titles)
	}
	// A release may name both shows. Only the show's own titles settle
	// whose folder a common parent is.
	if slices.ContainsFunc(own, func(folder string) bool { return matches(folder, listed) }) {
		return false
	}
	wanted := func(folder string) bool { return matches(folder, known) }
	checked := make([]bool, len(own))
	for _, f := range files {
		beside, n := foldersOf(f.Path), 0
		for n < min(len(own), len(beside)) && own[n] == beside[n] {
			n++
		}
		if n == len(own) || n == len(beside) || checked[n] || !isVideo(f.Path) || !wanted(beside[n]) {
			continue
		}
		checked[n] = true
		if slices.ContainsFunc(own[n:], wanted) {
			continue
		}
		if name := releaseparse.Parse(own[n]).Title; name != "" && other(t.EpisodeShowKey(), name) {
			return true
		}
	}
	return false
}

func foldersOf(file string) []string {
	parts := strings.Split(strings.Trim(keepPath(file), "/"), "/")
	return parts[:len(parts)-1]
}
