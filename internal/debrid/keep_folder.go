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

// KeepShowNames returns the titles by which a sibling can be recognized
// and all names that can protect a file. PackTitles are never evidence.
func KeepShowNames(rel core.Release, t *core.Title) (titles, all []string) {
	titles = []string{t.ShowTitle, t.ShowOriginalTitle, t.ShowEnglishTitle, t.SeasonTitle, releaseparse.Parse(rel.Name).Title, KeepFileShow(rel.Name)}
	titles = append(titles, t.ShowAlternativeTitles...)
	if rel.Target == nil {
		return titles, titles
	}
	titles = append(titles, rel.Target.ShowTitles...)
	return titles, append(titles, rel.Target.PackTitles...)
}

func titled(name string, titles []string) bool {
	return slices.ContainsFunc(titles, func(title string) bool {
		return title != "" && releaseparse.TitlesMatch(name, title)
	})
}

// Only a title can identify either side of the split. A language,
// season label or number cannot, even when it is also a show's title.
func folderTitle(folder string) string {
	name := releaseparse.Parse(folder).Title
	if releaseparse.SaysNoTitle(folder) || releaseparse.SaysNoTitle(name) ||
		releaseparse.KnownLanguage(folder) || releaseparse.KnownLanguage(name) {
		return ""
	}
	return name
}

// Where two video paths part, one folder must name the wanted show
// and the chosen file's folder must name another indexed show. Even
// generic names of the wanted show or season protect the file below
// the split. A shared parent protects only if it does not name both.
func ofAnotherShow(file string, files []File, rel core.Release, t *core.Title, other OtherShow) bool {
	own := foldersOf(file)
	if len(own) == 0 || KeepFileShow(file) != "" {
		return false
	}
	titles, all := KeepShowNames(rel, t)
	var wanted releaseparse.TitleNames
	wanted.Add(all...)
	protects := func(name string) bool {
		return wanted.MayName(name) || titled(name, all) || titled(releaseparse.Parse(name).Title, all)
	}
	if protects(path.Base(keepPath(file))) {
		return false
	}
	proof := make(map[string]bool)
	sibling := func(folder string) bool {
		if ok, seen := proof[folder]; seen {
			return ok
		}
		name := folderTitle(folder)
		ok := name != "" && (titled(folder, titles) || titled(name, titles))
		proof[folder] = ok
		return ok
	}
	checked := make([]bool, len(own))
	for _, f := range files {
		beside, n := foldersOf(f.Path), 0
		for n < min(len(own), len(beside)) && own[n] == beside[n] {
			n++
		}
		if n == len(own) || n == len(beside) || checked[n] || !isVideo(f.Path) || !sibling(beside[n]) {
			continue
		}
		checked[n] = true
		name := folderTitle(own[n])
		if name == "" || slices.ContainsFunc(own[n:], protects) {
			continue
		}
		var candidate releaseparse.TitleNames
		candidate.Add(name)
		if candidate.MayName(t.SeasonTitle) || slices.ContainsFunc(own[:n], func(parent string) bool {
			return protects(parent) && !candidate.MayName(parent)
		}) {
			continue
		}
		if other(t.EpisodeShowKey(), name) {
			return true
		}
	}
	return false
}

func foldersOf(file string) []string {
	parts := strings.Split(strings.Trim(keepPath(file), "/"), "/")
	return parts[:len(parts)-1]
}
