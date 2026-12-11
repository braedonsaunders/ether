package identify

import (
	"regexp"
	"strconv"
	"strings"
)

// ID tags Radarr, Sonarr, Jellyfin and tinyMediaManager write into
// folder and file names: {tmdb-603}, [tmdbid-603], {tmdb=603},
// {imdb-tt0133093}, [tvdbid-…], {anidb-…}. Case-insensitive.
var (
	reTMDBTag  = regexp.MustCompile(`(?i)[{\[]\s*tmdb(?:id)?\s*[-=_]\s*(\d+)\s*[}\]]`)
	reIMDBTag  = regexp.MustCompile(`(?i)[{\[]\s*imdb(?:id)?\s*[-=_]\s*(tt\d+)\s*[}\]]`)
	reTVDBTag  = regexp.MustCompile(`(?i)[{\[]\s*tvdb(?:id)?\s*[-=_]\s*(\d+)\s*[}\]]`)
	reAniDBTag = regexp.MustCompile(`(?i)[{\[]\s*anidb(?:id)?\s*[-=_]\s*(\d+)\s*[}\]]`)
	// A bare [tt0133093] is also common in the wild.
	reIMDBBare    = regexp.MustCompile(`(?i)[{\[(](tt\d{7,})[}\])]`)
	reEditionTag  = regexp.MustCompile(`(?i)[{\[]\s*edition\s*[-=_]\s*([^\]}]+?)\s*[}\]]`)
	reAnyTagStrip = regexp.MustCompile(`(?i)[{\[]\s*(?:tmdb|imdb|tvdb|anidb)(?:id)?\s*[-=_][^\]}]*[}\]]` +
		`|(?i)[{\[]\s*edition\s*[-=_][^\]}]*[}\]]` +
		`|(?i)[{\[(]tt\d{7,}[}\])]`)
)

// parseIDTags extracts every ID tag present in one name.
func parseIDTags(name string) IDs {
	var ids IDs
	if m := reTMDBTag.FindStringSubmatch(name); m != nil {
		ids.TMDB, _ = strconv.ParseInt(m[1], 10, 64)
	}
	if m := reIMDBTag.FindStringSubmatch(name); m != nil {
		ids.IMDB = strings.ToLower(m[1])
	} else if m := reIMDBBare.FindStringSubmatch(name); m != nil {
		ids.IMDB = strings.ToLower(m[1])
	}
	if m := reTVDBTag.FindStringSubmatch(name); m != nil {
		ids.TVDB, _ = strconv.ParseInt(m[1], 10, 64)
	}
	if m := reAniDBTag.FindStringSubmatch(name); m != nil {
		ids.AniDB, _ = strconv.ParseInt(m[1], 10, 64)
	}
	return ids
}

// parseEditionTag returns the {edition-…} value, or "".
func parseEditionTag(name string) string {
	if m := reEditionTag.FindStringSubmatch(name); m != nil {
		return strings.TrimSpace(m[1])
	}
	return ""
}

// stripTags removes ID and edition tags so title parsing sees clean text.
func stripTags(name string) string {
	return strings.TrimSpace(reAnyTagStrip.ReplaceAllString(name, " "))
}
