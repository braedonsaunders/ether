// Package appprefs stores each viewer's app settings on the server: the
// playback and app choices Vela shows under Settings (streaming quality,
// autoplay, "Are you still watching?", skip buttons, spoilers and brain rot
// mode). The viewer changes them from Vela, the owner from the viewer's
// console page, and Jellyfin and Emby clients read the ones they support
// from the user's configuration.
//
// Settings that already live in package selfservice (preferred quality,
// languages, libraries, Home rows and the owner's limits) are not repeated
// here.
package appprefs

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/store"
)

// Table is the per-viewer table this package owns.
const Table = "appprefs_viewers"

func init() {
	// A component of its own: never a version of another component.
	store.Register("appprefs", 1, `CREATE TABLE appprefs_viewers(viewer_id INTEGER PRIMARY KEY, document TEXT NOT NULL, updated_at INTEGER NOT NULL);`)
	store.RegisterViewerTable("appprefs", Table, "viewer_id", store.ViewerMergeMove)
}

// Choices, spelled as Vela stores them.
var (
	// StreamingQualities caps the picture on one kind of network; original
	// is no cap.
	StreamingQualities = []string{"original", "2160p", "1440p", "1080p", "720p", "480p", "360p", "240p", "144p"}
	// SkipModes is what a skip intro, credits or recap marker does.
	SkipModes = []string{"button", "automatic", "off"}
	// StillWatchingEpisodes asks "Are you still watching?" after this many
	// episodes in a row; 0 never asks.
	StillWatchingEpisodes = []int{0, 3, 5}
	// BrainRotShows places the side clip: off, in a corner or a split.
	BrainRotShows     = []string{"off", "corner", "split"}
	BrainRotCorners   = []string{"top-left", "top-right", "bottom-left", "bottom-right"}
	BrainRotSides     = []string{"left", "right", "top", "bottom"}
	BrainRotSizes     = []string{"small", "medium", "large"}
	BrainRotQualities = []string{"auto", "2160", "1440", "1080", "720", "480", "360", "240", "144"}
	// BrainRotDelays is the attention span: minutes watched before the clip
	// appears, 0 being right away.
	BrainRotDelays = []int{0, 1, 2, 5, 10, 15, 20, 30, 45, 60}
)

// MaxURL caps the brain rot link, as Vela does.
const MaxURL = 300

// Spoilers hides episode details the viewer has not watched yet.
type Spoilers struct {
	Stills    bool `json:"stills"`
	Summaries bool `json:"summaries"`
	Names     bool `json:"names"`
}

// BrainRot is the muted, looping YouTube clip Vela plays beside a title.
type BrainRot struct {
	Show    string `json:"show"`
	Corner  string `json:"corner"`
	Side    string `json:"side"`
	Size    string `json:"size"`
	Quality string `json:"quality"`
	// Delay is the attention span in minutes; 0 shows the clip right away.
	Delay int `json:"delay"`
	// URL is a YouTube link or video id; empty is Vela's default clip.
	URL string `json:"url"`
}

// Document is one viewer's app settings.
type Document struct {
	StreamingQualityWifi   string   `json:"streamingQualityWifi"`
	StreamingQualityMobile string   `json:"streamingQualityMobile"`
	AutoplayNext           bool     `json:"autoplayNext"`
	StillWatching          int      `json:"stillWatching"`
	SkipIntro              string   `json:"skipIntro"`
	SkipCredits            string   `json:"skipCredits"`
	SkipRecap              string   `json:"skipRecap"`
	HideSpoilers           Spoilers `json:"hideSpoilers"`
	BrainRot               BrainRot `json:"brainRot"`
}

// Reply is what Vela and the console read: the settings, whether the
// viewer (or the owner) ever saved them, and whether the viewer is a Kids
// account, which never gets brain rot mode.
type Reply struct {
	Settings Document `json:"settings"`
	Stored   bool     `json:"stored"`
	Kid      bool     `json:"kid"`
}

// Default is a viewer's settings before anyone changed them. It matches
// Vela's own defaults.
func Default() Document {
	return Document{
		StreamingQualityWifi:   "original",
		StreamingQualityMobile: "720p",
		AutoplayNext:           true,
		StillWatching:          3,
		SkipIntro:              "button",
		SkipCredits:            "button",
		SkipRecap:              "button",
		BrainRot:               BrainRot{Show: "off", Corner: "bottom-right", Side: "right", Size: "medium", Quality: "auto"},
	}
}

// Invalid is a change that breaks a rule; its text is shown to the person
// who made it.
type Invalid string

func (e Invalid) Error() string { return string(e) }

// Validate checks every value. A kid profile's brain rot mode is turned off
// instead of refused: it is not offered to Kids accounts.
func (d *Document) Validate(kid bool) error {
	switch {
	case !slices.Contains(StreamingQualities, d.StreamingQualityWifi):
		return Invalid("Streaming quality on Wi-Fi is not one of the choices.")
	case !slices.Contains(StreamingQualities, d.StreamingQualityMobile):
		return Invalid("Streaming quality on mobile data is not one of the choices.")
	case !slices.Contains(StillWatchingEpisodes, d.StillWatching):
		return Invalid("Are you still watching? asks after 3 or 5 episodes, or never.")
	case !slices.Contains(SkipModes, d.SkipIntro), !slices.Contains(SkipModes, d.SkipCredits), !slices.Contains(SkipModes, d.SkipRecap):
		return Invalid("Skip intro, credits and recap are Button, Automatic or Off.")
	case !slices.Contains(BrainRotShows, d.BrainRot.Show):
		return Invalid("Brain rot mode is off, in a corner or split screen.")
	case !slices.Contains(BrainRotCorners, d.BrainRot.Corner):
		return Invalid("Brain rot corner is not one of the choices.")
	case !slices.Contains(BrainRotSides, d.BrainRot.Side):
		return Invalid("Brain rot clip side is not one of the choices.")
	case !slices.Contains(BrainRotSizes, d.BrainRot.Size):
		return Invalid("Brain rot size is small, medium or large.")
	case !slices.Contains(BrainRotQualities, d.BrainRot.Quality):
		return Invalid("Brain rot clip quality is not one of the choices.")
	case !slices.Contains(BrainRotDelays, d.BrainRot.Delay):
		return Invalid("Brain rot attention span is not one of the choices.")
	}
	d.BrainRot.URL = strings.TrimSpace(d.BrainRot.URL)
	if utf8.RuneCountInString(d.BrainRot.URL) > MaxURL {
		return Invalid("The brain rot link is too long.")
	}
	if d.BrainRot.URL != "" && YouTubeVideoID(d.BrainRot.URL) == "" {
		return Invalid("The brain rot link isn't a YouTube link.")
	}
	if kid {
		d.BrainRot.Show = "off"
	}
	return nil
}

// Patch applies a change (any subset of a Document's fields) to current and
// validates the result. Unknown fields are refused.
func Patch(current Document, raw json.RawMessage, kid bool) (Document, error) {
	next := current
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&next); err != nil {
		return current, Invalid("Those settings could not be read.")
	}
	if dec.More() {
		return current, Invalid("Those settings could not be read.")
	}
	if err := next.Validate(kid); err != nil {
		return current, err
	}
	return next, nil
}

// YouTubeVideoID is the video id in a YouTube link (watch, youtu.be,
// Shorts, embed, live or music) or a bare id, or "" for anything else.
func YouTubeVideoID(link string) string {
	text := strings.TrimSpace(link)
	if videoID(text) {
		return text
	}
	if !strings.Contains(text, "://") {
		text = "https://" + text
	}
	u, err := url.Parse(text)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	for _, prefix := range []string{"www.", "m.", "music."} {
		if trimmed, ok := strings.CutPrefix(host, prefix); ok {
			host = trimmed
			break
		}
	}
	parts := strings.FieldsFunc(u.Path, func(r rune) bool { return r == '/' })
	id := ""
	switch host {
	case "youtu.be":
		if len(parts) > 0 {
			id = parts[0]
		}
	case "youtube.com", "youtube-nocookie.com":
		switch {
		case len(parts) > 0 && parts[0] == "watch":
			id = u.Query().Get("v")
		case len(parts) > 1 && slices.Contains([]string{"shorts", "embed", "live", "v"}, parts[0]):
			id = parts[1]
		}
	}
	if videoID(id) {
		return id
	}
	return ""
}

func videoID(s string) bool {
	if len(s) != 11 {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

// Bitrate is the most a stream may use, in bits per second, for a
// streaming quality; 0 is no cap. The rungs match Vela's.
func Bitrate(quality string) int {
	switch quality {
	case "2160p":
		return 40_000_000
	case "1440p":
		return 20_000_000
	case "1080p":
		return 10_000_000
	case "720p":
		return 4_000_000
	case "480p":
		return 1_500_000
	case "360p":
		return 720_000
	case "240p":
		return 420_000
	case "144p":
		return 208_000
	}
	return 0
}

// cacheTTL bounds how long another node's write can go unseen. A write on
// this node is seen at once.
const cacheTTL = 15 * time.Second

type cached struct {
	doc    Document
	stored bool
	at     time.Time
}

// Store reads and writes documents. Jellyfin and Emby read them on every
// user lookup, so reads come from a short-lived in-memory copy.
type Store struct {
	db    *sql.DB
	now   func() time.Time
	mu    sync.Mutex
	cache map[int64]cached
}

// New returns a Store on db.
func New(db *sql.DB) *Store {
	return &Store{db: db, now: time.Now, cache: map[int64]cached{}}
}

// Get reads a viewer's settings and whether any are stored. A viewer with
// none, or a document that cannot be read, gets Default.
func (s *Store) Get(ctx context.Context, viewerID int64) (Document, bool, error) {
	if s == nil || viewerID <= 0 {
		return Default(), false, nil
	}
	s.mu.Lock()
	entry, ok := s.cache[viewerID]
	s.mu.Unlock()
	if ok && s.now().Sub(entry.at) < cacheTTL {
		return entry.doc, entry.stored, nil
	}
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT document FROM appprefs_viewers WHERE viewer_id=?`, viewerID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		s.remember(viewerID, Default(), false)
		return Default(), false, nil
	}
	if err != nil {
		return Default(), false, err
	}
	// Fields added later keep their defaults.
	doc := Default()
	if json.Unmarshal([]byte(raw), &doc) != nil || doc.Validate(false) != nil {
		doc = Default()
	}
	s.remember(viewerID, doc, true)
	return doc, true, nil
}

func (s *Store) remember(viewerID int64, doc Document, stored bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.cache) > 4096 {
		clear(s.cache)
	}
	s.cache[viewerID] = cached{doc: doc, stored: stored, at: s.now()}
}

// Put validates and stores a viewer's settings.
func (s *Store) Put(ctx context.Context, viewerID int64, doc Document, kid bool) (Document, error) {
	if s == nil || viewerID <= 0 {
		return doc, errors.New("appprefs: invalid viewer")
	}
	if err := doc.Validate(kid); err != nil {
		return doc, err
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return doc, err
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO appprefs_viewers(viewer_id,document,updated_at) VALUES(?,?,?)
		ON CONFLICT(viewer_id) DO UPDATE SET document=excluded.document,updated_at=excluded.updated_at`, viewerID, string(raw), s.now().Unix()); err != nil {
		return doc, err
	}
	s.remember(viewerID, doc, true)
	return doc, nil
}
