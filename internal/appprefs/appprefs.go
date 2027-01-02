// Package appprefs stores each viewer's app settings on the server: the
// playback and app choices Vela shows under Settings (autoplay, "Are you
// still watching?", skip buttons and spoilers). The viewer changes them from
// Vela, the owner from the viewer's console page, and Jellyfin and Emby
// clients read the ones they support from the user's configuration.
//
// Streaming quality is not here: a phone and a TV need different values, so
// it stays on each device.
package appprefs

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"time"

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
	// SkipModes is what a skip intro, credits or recap marker does.
	SkipModes = []string{"button", "automatic", "off"}
	// StillWatchingEpisodes asks "Are you still watching?" after this many
	// episodes in a row; 0 never asks.
	StillWatchingEpisodes = []int{0, 3, 5}
)

// Spoilers hides episode details the viewer has not watched yet.
type Spoilers struct {
	Stills    bool `json:"stills"`
	Summaries bool `json:"summaries"`
	Names     bool `json:"names"`
}

// Document is one viewer's app settings.
type Document struct {
	AutoplayNext  bool     `json:"autoplayNext"`
	StillWatching int      `json:"stillWatching"`
	SkipIntro     string   `json:"skipIntro"`
	SkipCredits   string   `json:"skipCredits"`
	SkipRecap     string   `json:"skipRecap"`
	HideSpoilers  Spoilers `json:"hideSpoilers"`
}

// Reply is what Vela and the console read: the settings, and whether the
// viewer (or the owner) ever saved them.
type Reply struct {
	Settings Document `json:"settings"`
	Stored   bool     `json:"stored"`
}

// Default is a viewer's settings before anyone changed them. It matches
// Vela's own defaults.
func Default() Document {
	return Document{
		AutoplayNext:  true,
		StillWatching: 3,
		SkipIntro:     "button",
		SkipCredits:   "button",
		SkipRecap:     "button",
	}
}

// Invalid is a change that breaks a rule; its text is shown to the person
// who made it.
type Invalid string

func (e Invalid) Error() string { return string(e) }

// Validate checks every value.
func (d Document) Validate() error {
	switch {
	case !slices.Contains(StillWatchingEpisodes, d.StillWatching):
		return Invalid("Are you still watching? asks after 3 or 5 episodes, or never.")
	case !slices.Contains(SkipModes, d.SkipIntro), !slices.Contains(SkipModes, d.SkipCredits), !slices.Contains(SkipModes, d.SkipRecap):
		return Invalid("Skip intro, credits and recap are Button, Automatic or Off.")
	}
	return nil
}

// Patch applies a change (any subset of a Document's fields) to current and
// validates the result. Unknown fields are refused.
func Patch(current Document, raw json.RawMessage) (Document, error) {
	next := current
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&next); err != nil {
		return current, Invalid("Those settings could not be read.")
	}
	if dec.More() {
		return current, Invalid("Those settings could not be read.")
	}
	if err := next.Validate(); err != nil {
		return current, err
	}
	return next, nil
}

// Store reads and writes documents. Every read is one lookup by primary key
// and keeps no copy, so a change made on any node is seen at once.
type Store struct {
	db  *sql.DB
	now func() time.Time
}

// New returns a Store on db.
func New(db *sql.DB) *Store {
	return &Store{db: db, now: time.Now}
}

// Get reads a viewer's settings and whether any are stored. A viewer with
// none, or a document that cannot be read, gets Default.
func (s *Store) Get(ctx context.Context, viewerID int64) (Document, bool, error) {
	if s == nil || viewerID <= 0 {
		return Default(), false, nil
	}
	return read(ctx, s.db, viewerID)
}

// read answers from the database itself.
func read(ctx context.Context, q interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}, viewerID int64) (Document, bool, error) {
	var raw string
	err := q.QueryRowContext(ctx, `SELECT document FROM appprefs_viewers WHERE viewer_id=?`, viewerID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return Default(), false, nil
	}
	if err != nil {
		return Default(), false, err
	}
	return decode(raw), true, nil
}

// decode reads a stored document. Fields added later keep their defaults, and
// a document that cannot be read is Default.
func decode(raw string) Document {
	doc := Default()
	if json.Unmarshal([]byte(raw), &doc) != nil || doc.Validate() != nil {
		doc = Default()
	}
	return doc
}

// GetMany reads the settings of the viewers on one page at once. A viewer with
// none stored is not in the answer.
func (s *Store) GetMany(ctx context.Context, viewerIDs []int64) (map[int64]Document, error) {
	out := make(map[int64]Document, len(viewerIDs))
	if s == nil || len(viewerIDs) == 0 {
		return out, nil
	}
	ids, err := json.Marshal(viewerIDs)
	if err != nil {
		return nil, err
	}
	wanted := `SELECT value FROM json_each(?)`
	if store.DialectOf(s.db) == store.Postgres {
		wanted = `SELECT CAST(value AS BIGINT) FROM json_array_elements_text(CAST(? AS JSON))`
	}
	rows, err := s.db.QueryContext(ctx, `SELECT viewer_id,document FROM appprefs_viewers WHERE viewer_id IN (`+wanted+`)`, string(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var raw string
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, err
		}
		out[id] = decode(raw)
	}
	return out, rows.Err()
}

// Save applies a change (see Patch) to the stored settings. It reads them in
// the transaction that writes them, so a change another node made a moment
// ago is kept.
func (s *Store) Save(ctx context.Context, viewerID int64, change json.RawMessage) (Document, error) {
	return s.save(ctx, viewerID, change, false)
}

// SaveFirst is Save for the settings a device had before the server kept any.
// It writes only while nothing is stored for the viewer. Otherwise it answers
// what is stored: the owner may have chosen something since the device asked.
func (s *Store) SaveFirst(ctx context.Context, viewerID int64, settings json.RawMessage) (Document, error) {
	return s.save(ctx, viewerID, settings, true)
}

func (s *Store) save(ctx context.Context, viewerID int64, change json.RawMessage, first bool) (Document, error) {
	if s == nil || viewerID <= 0 {
		return Default(), errors.New("appprefs: invalid viewer")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Default(), err
	}
	defer tx.Rollback()
	// A viewer without a row has none to lock, so the lock is on a key.
	if err := store.LockKey(ctx, store.DialectOf(s.db), tx, "app-settings:"+strconv.FormatInt(viewerID, 10)); err != nil {
		return Default(), err
	}
	current, stored, err := read(ctx, tx, viewerID)
	if err != nil {
		return Default(), err
	}
	if first && stored {
		return current, nil
	}
	doc, err := Patch(current, change)
	if err != nil {
		return current, err
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return current, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO appprefs_viewers(viewer_id,document,updated_at) VALUES(?,?,?)
		ON CONFLICT(viewer_id) DO UPDATE SET document=excluded.document,updated_at=excluded.updated_at`, viewerID, string(raw), s.now().Unix()); err != nil {
		return current, err
	}
	if err := tx.Commit(); err != nil {
		return current, err
	}
	return doc, nil
}
