package releaseparse

import (
	"regexp"
	"strings"
)

// editionPatterns are checked in order; earlier entries win when a release
// name carries more than one marker ("IMAX Extended" is the Extended cut).
// cut is whether the film itself is another one, not only its disc or picture
// (ReleaseCut).
var editionPatterns = [...]struct {
	needles []string
	name    string
	cut     bool
}{
	{[]string{"director's cut", "directors cut", "director cut"}, "Director's Cut", true},
	{[]string{"final cut"}, "Final Cut", true},
	{[]string{"ultimate cut", "ultimate edition"}, "Ultimate Edition", true},
	{[]string{"extended cut", "extended edition", "extended"}, "Extended", true},
	{[]string{"special edition"}, "Special Edition", true},
	{[]string{"anniversary edition"}, "Anniversary Edition", false},
	{[]string{"open matte"}, "Open Matte", false},
	{[]string{"imax enhanced", "imax"}, "IMAX", false},
	{[]string{"unrated cut", "unrated"}, "Unrated", true},
	{[]string{"uncut"}, "Uncut", true},
	{[]string{"remastered"}, "Remastered", false},
	{[]string{"restored", "restoration"}, "Restored", false},
	{[]string{"theatrical cut", "theatrical"}, "Theatrical", false},
	{[]string{"criterion"}, "Criterion", false},
	{[]string{"international cut"}, "International Cut", true},
	{[]string{"european cut"}, "European Cut", true},
	{[]string{"american cut"}, "American Cut", true},
	{[]string{"assembly cut"}, "Assembly Cut", true},
	{[]string{"workprint"}, "Workprint", false}, // an early copy, as a cinema recording is
}

// MaxVersionEditions bounds the recognized cuts in a version menu.
const MaxVersionEditions = len(editionPatterns)

var editionReplacer = strings.NewReplacer(".", " ", "_", " ", "’", "'", "-", " ", "(", " ", ")", " ", "[", " ", "]", " ")

// Edition tags in curated filenames can also carry owner-defined labels.
var editionTag = regexp.MustCompile(`(?i)[{\[]\s*edition\s*[-=_]\s*([^\]}]+?)\s*[}\]]`)

func splitEditionTag(name string) (stem, label string) {
	if m := editionTag.FindStringSubmatch(name); m != nil {
		return strings.TrimSpace(editionTag.ReplaceAllString(name, " ")), strings.TrimSpace(m[1])
	}
	return name, ""
}

// StripEditionTag removes the structured edition tag from a filename.
func StripEditionTag(name string) string {
	stem, _ := splitEditionTag(name)
	return stem
}

// ParseEdition identifies labels in a metadata fragment or standalone label.
func ParseEdition(name string) string {
	return resolveEdition("", name, false)
}

func resolveEdition(explicit, tokens string, metadata bool) string {
	if explicit != "" {
		return explicit
	}
	s := strings.ToLower(tokens)
	s = editionReplacer.Replace(s)
	s = " " + strings.Join(strings.Fields(s), " ") + " "
	for _, p := range editionPatterns {
		for _, n := range p.needles {
			// s is space-padded, so this requires whole-word matches.
			if strings.Contains(s, " "+n+" ") {
				return p.name
			}
		}
	}
	// Abbreviated cuts: a bare "DC" token (not the comics brand at title
	// start) means Director's Cut in scene naming ("Movie.1999.DC.1080p").
	if strings.Contains(s, " dc ") && (metadata || !strings.HasPrefix(strings.TrimSpace(s), "dc ")) {
		return "Director's Cut"
	}
	return ""
}

// DefaultVersionEdition names the cut of a release that names none, in a
// menu that lists several cuts.
const DefaultVersionEdition = "Theatrical"

// VersionEditionLabel normalizes a detected or explicitly tagged edition.
// Match the entire label so custom tags cannot be mistaken for known cuts.
func VersionEditionLabel(edition string) string {
	if edition == "" {
		return ""
	}
	label := strings.Join(strings.Fields(editionReplacer.Replace(strings.ToLower(edition))), " ")
	if label == "dc" {
		return "Director's Cut"
	}
	for _, pattern := range editionPatterns {
		if strings.EqualFold(label, pattern.name) {
			return pattern.name
		}
		for _, alias := range pattern.needles {
			if label == alias {
				return pattern.name
			}
		}
	}
	return ""
}
