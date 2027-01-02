package nzb

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"slices"
	"strings"
)

// MetaEpisode is the <meta> type that tells the stream engine which episode
// of a multi-episode archive to play ("season:episode:absolute[,s:e...][,single|through]").
const MetaEpisode = "ether-episode"

// EpisodeHint is the wanted episode of a season held inside an archive.
// SingleOK allows a sole episode-unnamed member (for example, an obfuscated
// filename inside a combined-episode archive such as S01E01E02) to play when
// no member explicitly names the target episode.
type EpisodeHint struct {
	Season, Episode, Absolute int
	Aliases                   [][2]int
	SingleOK                  bool
	ThroughNumbered           bool
}

// String is the <meta> value for h.
func (h EpisodeHint) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d:%d:%d", h.Season, h.Episode, h.Absolute)
	for _, a := range h.Aliases {
		if a[0] > 0 && a[1] > 0 {
			fmt.Fprintf(&b, ",%d:%d", a[0], a[1])
		}
	}
	if h.ThroughNumbered {
		b.WriteString(",through")
	} else if h.SingleOK {
		b.WriteString(",single")
	}
	return b.String()
}

// EpisodeHint returns the document's episode hint, if it has a valid one.
func (n *NZB) EpisodeHint() (EpisodeHint, bool) {
	var h EpisodeHint
	v := strings.TrimSpace(n.MetaValue(MetaEpisode))
	if v == "" {
		return h, false
	}
	parts := strings.Split(v, ",")
	if c, err := fmt.Sscanf(parts[0], "%d:%d:%d", &h.Season, &h.Episode, &h.Absolute); err != nil || c != 3 || h.Episode <= 0 {
		return EpisodeHint{}, false
	}
	for _, part := range parts[1:] {
		if part == "through" {
			h.ThroughNumbered = true
			continue
		}
		if strings.TrimSpace(part) == "single" {
			h.SingleOK = true
			continue
		}
		var s, e int
		if c, err := fmt.Sscanf(part, "%d:%d", &s, &e); err == nil && c == 2 && s > 0 && e > 0 {
			h.Aliases = append(h.Aliases, [2]int{s, e})
		}
	}
	return h, true
}

// MetaRuntimeExcluded lists the first article IDs of posted files already
// tried and ruled out by the playback runtime gate.
const MetaRuntimeExcluded = "ether-runtime-excluded"

// MetaMember names the one file inside a posting that is to be played (MemberHint). No
// other is played in its place, whatever the other hints say.
const MetaMember = "ether-member"

// MemberHint is a file as the stored layout names it, and the posted files it is in, by
// their place in the document. The document is never narrowed to them: what is cached of
// a release goes by the place of its articles.
type MemberHint struct {
	Name  string `json:"name"`
	Files []int  `json:"files"`
}

func (h MemberHint) String() string { b, _ := json.Marshal(h); return string(b) }

// MemberHint returns the document's member hint, if it has one that can be followed.
func (n *NZB) MemberHint() (h MemberHint, ok bool) {
	if json.Unmarshal([]byte(n.MetaValue(MetaMember)), &h) != nil || h.Name == "" || len(h.Files) == 0 {
		return MemberHint{}, false
	}
	for _, i := range h.Files {
		if i < 0 || i >= len(n.Files) {
			return MemberHint{}, false
		}
	}
	return h, true
}

// MemberName is the file that data, a document Ether wrote, names as the one to play, ""
// without one. It reads no more than the head.
func MemberName(data []byte) string {
	head, _, _ := bytes.Cut(data, []byte("<file "))
	_, rest, named := bytes.Cut(head, []byte(`<meta type="`+MetaMember+`">`))
	value, _, _ := bytes.Cut(rest, []byte("</meta>"))
	var h MemberHint
	if !named || xml.Unmarshal(slices.Concat([]byte("<m>"), value, []byte("</m>")), &value) != nil || json.Unmarshal(value, &h) != nil {
		return ""
	}
	return h.Name
}

// MetaMovie carries the requested movie identity and audio language preferences
// into multi-file NZB and archive member selection.
const MetaMovie = "ether-movie"

type MovieHint struct {
	Titles           []string `json:"Titles,omitempty"`
	Year             int      `json:"Year,omitempty"`
	WantedLanguages  []string `json:"WantedLanguages,omitempty"`
	OriginalLanguage string   `json:"OriginalLanguage,omitempty"`
}

func (h MovieHint) String() string { b, _ := json.Marshal(h); return string(b) }
func (n *NZB) MovieHint() (MovieHint, bool) {
	var h MovieHint
	err := json.Unmarshal([]byte(n.MetaValue(MetaMovie)), &h)
	return h, err == nil && (len(h.Titles) > 0 || len(h.WantedLanguages) > 0)
}

// MetaNonVideo carries non-video release selection intent (explicit posted
// file, archive member, or media MIME) from a plugin release target into the
// stream engine.
const MetaNonVideo = "ether-nonvideo"

// MetaSubjectNames preserves original subject-derived file names (keyed by
// 0-based file index in the emitted NZB) when re-encoding rewrites a file's
// subject to carry a PAR2/yEnc-learned name.
const MetaSubjectNames = "ether-subject-names"

// TrackHint identifies a track inside a multi-track audio release or archive.
type TrackHint struct {
	Disc   int    `json:"disc,omitempty"`
	Number int    `json:"number,omitempty"`
	Title  string `json:"title,omitempty"`
}

// NonEmpty reports whether the hint specifies a track number or title.
func (t *TrackHint) NonEmpty() bool {
	return t != nil && (t.Number > 0 || strings.TrimSpace(t.Title) != "")
}

// NonVideoHint tells the stream engine to serve a non-video file directly
// (loose file or archive member) instead of running video-only heuristics.
type NonVideoHint struct {
	ExplicitFile bool       `json:"explicitFile,omitempty"`
	ExactFile    string     `json:"exactFile,omitempty"`
	RawFile      bool       `json:"rawFile,omitempty"`
	Member       string     `json:"member,omitempty"`
	MemberIndex  *int       `json:"memberIndex,omitempty"`
	Track        *TrackHint `json:"track,omitempty"`
	MIME         string     `json:"mime,omitempty"`
}

func (h NonVideoHint) String() string { b, _ := json.Marshal(h); return string(b) }

// NonVideoHint returns the document's non-video selection hint, if present.
func (n *NZB) NonVideoHint() (NonVideoHint, bool) {
	raw := strings.TrimSpace(n.MetaValue(MetaNonVideo))
	if raw == "" {
		return NonVideoHint{}, false
	}
	var h NonVideoHint
	if err := json.Unmarshal([]byte(raw), &h); err != nil {
		return NonVideoHint{}, false
	}
	if !h.ExplicitFile && !h.RawFile && h.Member == "" && h.MemberIndex == nil && !h.Track.NonEmpty() && !IsNonVideoMIME(h.MIME) {
		return NonVideoHint{}, false
	}
	return h, true
}
