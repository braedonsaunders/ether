// Package selfservice stores what a viewer changes for themselves on
// /ether/me, and which of those settings the owner locked.
//
// The settings themselves mostly live in their usual stores (safety policy,
// track preferences, Live TV policy, catalogue rules and the user record).
// This package keeps only what has no other home: the owner's locks, the
// libraries a viewer hid or reordered, the Home row kinds they hid, the
// adult libraries the owner turned on for them and the viewer's own
// catalogue hide rules (which only ever hide more; see package catalog).
//
// Lock default: every setting starts unlocked, except one the owner already
// restricted for this viewer (a rating limit, a bedtime, blocked genres and
// so on) when the viewer has no stored document yet. That setting starts
// locked, so upgrading Ether never lets a viewer silently remove a limit the
// owner set. The first write (by the viewer or the owner) stores every lock
// explicitly, so a limit the viewer later sets for themselves does not lock
// them out. After that, whenever the owner sets or changes a restricting
// value from the console, that setting locks again (the owner can unlock
// it), so a viewer can never undo a limit the owner just set.
package selfservice

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Table is the per-viewer table this package owns. selfservice_meta only
// records one-time steps.
const Table = "selfservice_viewers"

func init() {
	store.Register("selfservice", 1, `CREATE TABLE selfservice_viewers(viewer_id INTEGER PRIMARY KEY, document TEXT NOT NULL, revision INTEGER NOT NULL);`)
	store.RegisterViewerTable("selfservice", Table, "viewer_id", store.ViewerMergeMove)
	store.Register("selfservice", 2, `CREATE TABLE selfservice_meta(key TEXT PRIMARY KEY, value TEXT NOT NULL);`)
}

// Setting keys. Each names one group of settings on /ether/me and one
// "Locked by owner" switch on the viewer's console page.
const (
	KeyLibraries = "libraries"
	KeyHome      = "home"
	KeyLanguages = "languages"
	KeyQuality   = "quality"
	KeyRating    = "rating"
	KeyBedtime   = "bedtime"
	KeyBlocked   = "blocked"
	KeyLiveTV    = "livetv"
	KeyCatalogue = "catalogue"
)

// Keys lists every setting key in display order.
var Keys = []string{KeyLibraries, KeyHome, KeyLanguages, KeyQuality, KeyRating, KeyBedtime, KeyBlocked, KeyLiveTV, KeyCatalogue}

// kidKeys are the settings a Kids account may change: the rest are a
// parent's or the owner's. Libraries and own hide rules only ever hide more
// of what the account may already see, so they cannot undo a parent's or the
// owner's block.
var kidKeys = map[string]bool{KeyLibraries: true, KeyHome: true, KeyLanguages: true, KeyQuality: true, KeyCatalogue: true}

// KeysFor lists the setting keys a viewer may see and change, kid or not.
func KeysFor(kid bool) []string {
	if !kid {
		return slices.Clone(Keys)
	}
	out := make([]string, 0, len(kidKeys))
	for _, key := range Keys {
		if kidKeys[key] {
			out = append(out, key)
		}
	}
	return out
}

// Allowed reports whether a viewer, kid or not, may change key at all.
func Allowed(key string, kid bool) bool {
	return slices.Contains(Keys, key) && (!kid || kidKeys[key])
}

// HomeRowKinds are the Home row families a viewer may hide. They are the
// stable frontend.Row.Kind values the row producers set.
var HomeRowKinds = []string{
	"continue-watching", "up-next", "favorites", "watchlist", "playlists",
	"recently-added", "new-releases", "trending", "popular", "top-10",
	"top-rated", "because-you-watched", "hidden-gems", "popular-on-server",
}

// ValidRowKind reports whether kind is a Home row kind a viewer may hide.
func ValidRowKind(kind string) bool { return slices.Contains(HomeRowKinds, kind) }

// Document is one viewer's stored self-service state.
type Document struct {
	// Locks maps a setting key to true when the owner locked it. A stored
	// document lists every key; see the package comment for the default.
	Locks map[string]bool `json:"locks,omitempty"`
	// HiddenLibraries are libraries the viewer may open but hid from their
	// own library lists.
	HiddenLibraries []int64 `json:"hiddenLibraries,omitempty"`
	// LibraryOrder is the viewer's own library order; libraries missing from
	// it keep their place after the ordered ones.
	LibraryOrder []int64 `json:"libraryOrder,omitempty"`
	// HiddenRows are Home row kinds the viewer hid.
	HiddenRows []string `json:"hiddenRows,omitempty"`
	// AdultLibraries are adult plugin libraries the owner turned on for this
	// viewer. Every other adult library stays hidden for them.
	AdultLibraries []int64 `json:"adultLibraries,omitempty"`
	// HideRules are the viewer's own catalogue hide rules. They sit on top
	// of the rules the owner applies and can only hide more; package
	// catalog reads them from this table.
	HideRules []core.LibraryExclusion `json:"hideRules,omitempty"`
}

// MaxHideRules caps a viewer's own catalogue hide rules.
const MaxHideRules = 20

// Locked reports whether key is locked. restricted is whether the owner's
// current value for key restricts the viewer; it decides only for a key the
// document does not list yet (no stored document, or a key added later).
func (d Document) Locked(key string, restricted bool) bool {
	if locked, ok := d.Locks[key]; ok {
		return locked
	}
	return restricted
}

// Materialize stores every lock explicitly, as Locked reads them now.
func (d *Document) Materialize(restricted map[string]bool) {
	locks := make(map[string]bool, len(Keys))
	for _, key := range Keys {
		locks[key] = d.Locked(key, restricted[key])
	}
	d.Locks = locks
}

// LockRestricted locks each of keys whose value now restricts the viewer,
// after the owner set or changed it. It reports whether a lock changed.
// The owner can unlock the setting again afterwards.
func (d *Document) LockRestricted(restricted map[string]bool, keys ...string) bool {
	d.Materialize(restricted)
	changed := false
	for _, key := range keys {
		if restricted[key] && !d.Locks[key] {
			d.Locks[key] = true
			changed = true
		}
	}
	return changed
}

// HiddenLibrary reports whether a library is hidden from the viewer's own
// lists: they hid it, or it is an adult library the owner has not turned on
// for them.
func (d Document) HiddenLibrary(id int64, adult bool) bool {
	if adult && !slices.Contains(d.AdultLibraries, id) {
		return true
	}
	return slices.Contains(d.HiddenLibraries, id)
}

// RowHidden reports whether the viewer hid a Home row kind.
func (d Document) RowHidden(kind string) bool {
	return kind != "" && slices.Contains(d.HiddenRows, kind)
}

// Arrange drops hidden items and moves the ones in order to the front, in
// that order. Items missing from order keep their relative place after them.
// The input slice is not changed.
func Arrange[T any](items []T, id func(T) int64, hidden func(T) bool, order []int64) []T {
	out := make([]T, 0, len(items))
	for _, item := range items {
		if hidden == nil || !hidden(item) {
			out = append(out, item)
		}
	}
	if len(order) == 0 {
		return out
	}
	rank := make(map[int64]int, len(order))
	for i, value := range order {
		if _, seen := rank[value]; !seen {
			rank[value] = i
		}
	}
	slices.SortStableFunc(out, func(a, b T) int {
		ra, oka := rank[id(a)]
		rb, okb := rank[id(b)]
		switch {
		case oka && okb:
			return ra - rb
		case oka:
			return -1
		case okb:
			return 1
		}
		return 0
	})
	return out
}

// CleanIDs drops non-positive and repeated ids, keeping the first order.
func CleanIDs(ids []int64) []int64 {
	seen := make(map[int64]bool, len(ids))
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id > 0 && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// cacheTTL bounds how long another node's write can go unseen. A write on
// this node is seen at once.
const cacheTTL = 15 * time.Second

type cached struct {
	doc Document
	at  time.Time
}

// Store reads and writes documents. Reads on hot paths (library lists and
// Home rows) come from a short-lived in-memory copy.
type Store struct {
	db    *sql.DB
	now   func() time.Time
	mu    sync.Mutex
	cache map[int64]cached

	// seen holds the Home row kinds Ether has shown each viewer since it
	// started, so their settings offer only rows they actually get.
	seenMu sync.Mutex
	seen   map[int64]map[string]struct{}
}

// New returns a Store on db.
func New(db *sql.DB) *Store {
	return &Store{db: db, now: time.Now, cache: map[int64]cached{}, seen: map[int64]map[string]struct{}{}}
}

// NoteHomeRows records the Home row kinds a viewer was just shown, before
// their own hidden rows are taken out. Only known kinds are kept.
func (s *Store) NoteHomeRows(viewerID int64, kinds []string) {
	if s == nil || viewerID <= 0 || len(kinds) == 0 {
		return
	}
	s.seenMu.Lock()
	defer s.seenMu.Unlock()
	set := s.seen[viewerID]
	for _, kind := range kinds {
		if !ValidRowKind(kind) {
			continue
		}
		if _, ok := set[kind]; ok {
			continue
		}
		if set == nil {
			set = map[string]struct{}{}
			s.seen[viewerID] = set
		}
		set[kind] = struct{}{}
	}
}

// OfferedRowKinds are the Home row kinds a viewer's settings list: the
// ones Ether has shown them, plus any they hid so they can bring it back,
// in HomeRowKinds order. Before Ether has shown them a Home it is every
// kind, since nothing is known yet.
func (s *Store) OfferedRowKinds(viewerID int64, hidden []string) []string {
	if s == nil {
		return HomeRowKinds
	}
	s.seenMu.Lock()
	set := s.seen[viewerID]
	out := make([]string, 0, len(HomeRowKinds))
	if len(set) > 0 {
		for _, kind := range HomeRowKinds {
			if _, ok := set[kind]; ok || slices.Contains(hidden, kind) {
				out = append(out, kind)
			}
		}
	}
	s.seenMu.Unlock()
	if len(out) == 0 {
		return HomeRowKinds
	}
	return out
}

// Get reads a viewer's document and whether one is stored.
func (s *Store) Get(ctx context.Context, viewerID int64) (Document, bool, error) {
	if s == nil || viewerID <= 0 {
		return Document{}, false, nil
	}
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT document FROM selfservice_viewers WHERE viewer_id=?`, viewerID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		s.remember(viewerID, Document{})
		return Document{}, false, nil
	}
	if err != nil {
		return Document{}, false, err
	}
	var doc Document
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		// A document that cannot be read hides nothing and keeps every
		// setting locked until the owner saves it again.
		doc = Document{Locks: map[string]bool{}}
		for _, key := range Keys {
			doc.Locks[key] = true
		}
	}
	s.remember(viewerID, doc)
	return doc, true, nil
}

// Cached is Get from the in-memory copy, read again after cacheTTL. A read
// error answers the empty document: hidden rows and libraries are a
// preference, never an access rule.
func (s *Store) Cached(ctx context.Context, viewerID int64) Document {
	if s == nil || viewerID <= 0 {
		return Document{}
	}
	s.mu.Lock()
	entry, ok := s.cache[viewerID]
	s.mu.Unlock()
	if ok && s.now().Sub(entry.at) < cacheTTL {
		return entry.doc
	}
	doc, _, err := s.Get(ctx, viewerID)
	if err != nil {
		return Document{}
	}
	return doc
}

func (s *Store) remember(viewerID int64, doc Document) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.cache) > 4096 {
		clear(s.cache)
	}
	s.cache[viewerID] = cached{doc: doc, at: s.now()}
}

// Put stores a viewer's document and bumps its revision, which Home caches
// read so a change shows on the next visit.
func (s *Store) Put(ctx context.Context, viewerID int64, doc Document) error {
	if s == nil || viewerID <= 0 {
		return errors.New("selfservice: invalid viewer")
	}
	doc.HiddenLibraries = CleanIDs(doc.HiddenLibraries)
	doc.LibraryOrder = CleanIDs(doc.LibraryOrder)
	doc.AdultLibraries = CleanIDs(doc.AdultLibraries)
	rows := make([]string, 0, len(doc.HiddenRows))
	for _, kind := range doc.HiddenRows {
		if ValidRowKind(kind) && !slices.Contains(rows, kind) {
			rows = append(rows, kind)
		}
	}
	doc.HiddenRows = rows
	raw, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO selfservice_viewers(viewer_id,document,revision) VALUES(?,?,1)
		ON CONFLICT(viewer_id) DO UPDATE SET document=excluded.document,revision=selfservice_viewers.revision+1`, viewerID, string(raw)); err != nil {
		return err
	}
	s.remember(viewerID, doc)
	return nil
}

// adultSeededKey marks SeedAdultLibraries as done.
const adultSeededKey = "adult-libraries-seeded"

// SeedAdultLibraries runs once per server, the first time adult libraries
// are known: a viewer who already watched something in an adult library
// keeps it turned on, so the update that hides adult libraries by default
// doesn't take them away from people using them. Everyone else, and every
// later viewer, starts with them off. watchers lists the viewers with plays
// in one library.
func (s *Store) SeedAdultLibraries(ctx context.Context, adult []int64, watchers func(context.Context, int64) ([]int64, error)) error {
	if s == nil || len(adult) == 0 {
		return nil
	}
	var done int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM selfservice_meta WHERE key=?`, adultSeededKey).Scan(&done); err != nil {
		return err
	}
	if done > 0 {
		return nil
	}
	turnOn := map[int64][]int64{}
	for _, lib := range CleanIDs(adult) {
		viewers, err := watchers(ctx, lib)
		if err != nil {
			return err
		}
		for _, viewer := range viewers {
			turnOn[viewer] = append(turnOn[viewer], lib)
		}
	}
	for viewer, libs := range turnOn {
		doc, _, err := s.Get(ctx, viewer)
		if err != nil {
			return err
		}
		doc.AdultLibraries = append(doc.AdultLibraries, libs...)
		if err := s.Put(ctx, viewer, doc); err != nil {
			return err
		}
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO selfservice_meta(key,value) VALUES(?,?) ON CONFLICT(key) DO NOTHING`, adultSeededKey, s.now().UTC().Format(time.RFC3339))
	return err
}
