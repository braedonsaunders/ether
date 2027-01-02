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

// showNames builds the lists for a common parent, a sibling and the
// chosen file's own folders. PackTitles can only protect a file.
func showNames(rel core.Release, t *core.Title) (show, sibling, own []string) {
	show = addTitles(nil, t.ShowTitle, t.ShowOriginalTitle, t.ShowEnglishTitle)
	show = addTitles(show, t.ShowAlternativeTitles...)
	sibling = addTitles(show, releaseparse.Parse(rel.Name).Title)
	if rel.Target == nil {
		return show, sibling, sibling
	}
	sibling = addTitles(sibling, rel.Target.ShowTitles...)
	return show, sibling, addTitles(sibling, rel.Target.PackTitles...)
}

// addTitles adds the titles that say one, each with its aliases.
func addTitles(names []string, titles ...string) []string {
	names = slices.Clip(names)
	for _, title := range titles {
		if title == "" || folderTitle(title) == "" {
			continue
		}
		names = append(names, title)
		for _, alias := range releaseparse.TitleAliases(title) {
			if folderTitle(alias) != "" {
				names = append(names, alias)
			}
		}
	}
	return names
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
// and the chosen file's folder must name another indexed show. Compare
// whole titles at and below the split. A common parent can name both.
func ofAnotherShow(file string, files []File, rel core.Release, t *core.Title, other OtherShow) bool {
	own := foldersOf(file)
	if len(own) == 0 || KeepFileShow(file) != "" {
		return false
	}
	show, titles, all := showNames(rel, t)
	// The season's title comes in the language of the catalogue ("Seizoen 1").
	// It counts only where the paths part: below, both shows can have it.
	season := addTitles(nil, t.SeasonTitle)
	var parentNames releaseparse.TitleNames
	parentNames.Add(show...)
	matches := func(folder string, names []string) bool {
		name := folderTitle(folder)
		return name != "" && (titled(folder, names) || titled(name, names))
	}
	protects := func(folder string) bool { return matches(folder, all) }
	if name := path.Base(keepPath(file)); protects(name) || matches(name, season) {
		return false
	}
	proof := make(map[string]bool)
	sibling := func(folder string) bool {
		if ok, seen := proof[folder]; seen {
			return ok
		}
		ok := matches(folder, titles) || matches(folder, season)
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
		if name == "" || matches(own[n], season) || slices.ContainsFunc(own[n:], protects) {
			continue
		}
		// A season can be listed as "Show: Season Name".
		if len(releaseparse.SubtitleAliases(t.SeasonTitle, []string{name})) != 0 {
			continue
		}
		var candidate releaseparse.TitleNames
		candidate.Add(name)
		if slices.ContainsFunc(own[:n], func(parent string) bool {
			return parentNames.MayName(parent) && !candidate.MayName(parent)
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
