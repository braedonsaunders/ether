package plex

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
)

// The finished Home of a viewer's app is saved, so that the first one after a start is
// read and not built from a thousand questions. It is the page as it was sent, with what
// it shows. It goes the way of any stored screen (homeEntry.use, shownNow): what the
// viewer may not see now is not on it, and a new one is built behind it. Only the counters
// of the stamp begin anew with each start, so the libraries and the limits
// they stand for are compared themselves.

const (
	savedHomeStore = "plex-home"
	// savedHomeVersion changes when an older page can't be read or shown any more.
	savedHomeVersion = 1
	// savedHomeEvery is how often the page of an app is saved while it is used. The last
	// one is saved when the server ends, so this is for one that is killed: an older page
	// is checked like any other, and each save is a write of some hundred kilobytes.
	savedHomeEvery = time.Hour
	// savedHomeMaxBytes is the largest page that is saved, packed.
	savedHomeMaxBytes = 4 << 20
	savedHomeMaxDoc   = 32 << 20
)

type savedHome struct {
	Version     int                `json:"version"`
	Hard        string             `json:"hard"`
	Own         string             `json:"own"`
	Rights      string             `json:"rights"`
	Layout      string             `json:"layout"`
	LayoutRows  map[string]string  `json:"layoutRows,omitempty"`
	KindItems   bool               `json:"pluginItems,omitempty"`
	Body        string             `json:"body"`
	Offset      *int               `json:"offset,omitempty"`
	Total       *int               `json:"total,omitempty"`
	BuiltAt     time.Time          `json:"builtAt"`
	Until       time.Time          `json:"until,omitzero"`
	Rows        []string           `json:"rows"`
	Impressions []savedImpression  `json:"impressions,omitempty"`
	Warm        frontend.RatingKey `json:"warm,omitempty"`
	Section     int                `json:"section,omitempty"`
	Shows       savedHomeShows     `json:"shows"`
	// Titles is what the database counted of all titles when the page of a viewer with
	// limits was begun, at Since.
	Titles string    `json:"counted,omitempty"`
	Since  time.Time `json:"since,omitzero"`
	// Held are the titles on it with a rating from Plex above the limit that didn't count
	// then. It can begin to at any time, and nothing tells of that.
	Held []frontend.RatingKey `json:"held,omitempty"`
}

type savedImpression struct {
	ID    string               `json:"id"`
	Title string               `json:"title,omitempty"`
	Keys  []frontend.RatingKey `json:"keys"`
}

type savedHomeShows struct {
	Titles      []frontend.RatingKey            `json:"titles"`
	Collections map[frontend.RatingKey]string   `json:"collections,omitempty"`
	Cards       map[frontend.RatingKey][]string `json:"cards"`
	Named       map[frontend.RatingKey][]string `json:"named,omitempty"`
	Live        []savedAiring                   `json:"live,omitempty"`
	LiveRows    []string                        `json:"liveRows,omitempty"`
	Stored      []frontend.RatingKey            `json:"stored"`
	Playable    []frontend.RatingKey            `json:"playable,omitempty"`
	UpNext      bool                            `json:"upNext,omitempty"`
	Unknown     []string                        `json:"unknown,omitempty"`
}

type savedAiring struct {
	Channel string `json:"channel"`
	Start   int64  `json:"start"`
	End     int64  `json:"end"`
	Card    string `json:"card"`
	Row     string `json:"row"`
}

// countedHomeInputs are the parts of a stamp that are counted in memory, and what they
// count is either compared itself (savedHomeInputs) or asked for again for each title.
var countedHomeInputs = []string{"libraries", "library contents", "grants", "accounts", "safety", "episode order",
	"availability", "play versions", "layout", "collection rows", "playing"}

// savedHomeInputs names what the libraries, the viewer's limits and the
// layout are now, by content. Both are empty when that can't be told.
func (s *Server) savedHomeInputs(ctx context.Context, pr *Request) (rights, layout string) {
	source := s.getHost().SavedPageInputs
	if source == nil || pr == nil || pr.User == nil {
		return "", ""
	}
	rights, layout, err := source(ctx, pr.User)
	if err != nil || rights == "" || layout == "" {
		return "", ""
	}
	// The libraries as this viewer has them, also by the clock.
	sum := sha256.New()
	fmt.Fprintf(sum, "%s\n%t\n", rights, s.plexMetaOn())
	for _, sec := range s.sectionsByID(ctx).ordered {
		if s.canSeeSectionCtx(ctx, pr.User, sec.ID) {
			fmt.Fprintf(sum, "%d|%s|%q|%t\n", sec.ID, sec.Type, sec.Title, sec.Mixed)
		}
	}
	return hex.EncodeToString(sum.Sum(nil)), layout
}

// savedHomeTitles is Host.SavedPageTitles, or empty when that can't be told.
func (s *Server) savedHomeTitles(ctx context.Context) string {
	source := s.getHost().SavedPageTitles
	if source == nil {
		return ""
	}
	name, err := source(ctx)
	if err != nil {
		return ""
	}
	return name
}

// titlesAsSaved reports that no title on a saved page can have become one that its viewer
// may not see: nothing about any title has changed that could do that, and Plex has rated
// none of these since. It takes a few reads, and to ask for each title some hundred.
func (s *Server) titlesAsSaved(ctx context.Context, pr *Request, saved *savedHome) bool {
	if saved.Titles == "" || saved.Since.IsZero() || !responseexpiry.Valid(saved.Until, s.now()) || saved.Titles != s.savedHomeTitles(ctx) {
		return false
	}
	if pr.User.MaxContentRating == "" {
		return true
	}
	since := s.getHost().RatingsSince
	if since == nil {
		return false
	}
	if rated, err := since(ctx, saved.Since, saved.Shows.Titles); err != nil || rated {
		return false
	}
	if len(saved.Held) == 0 {
		return true
	}
	allowed, err := s.allowedHomeTitles(ctx, pr, saved.Held)
	return err == nil && !slices.ContainsFunc(saved.Held, func(key frontend.RatingKey) bool { return !allowed[key] })
}

func savesHome(route string) bool { return route == "hubs" || route == "hubs/promoted" }

func savedHomeConfig(key string) string { return key + "\n" }

// saveHome keeps a whole screen beyond the end of the server.
func (s *Server) saveHome(e *homeEntry) {
	store := s.getHost().PersonalHomes
	if store == nil || !savesHome(e.route) || e.savedRights == "" || e.partial || e.outcome != homeComplete || len(e.rows) == 0 || !e.shows.collected ||
		len(e.body) > homeCacheMaxBytes/8 {
		return
	}
	c := s.homeCache()
	c.mu.Lock()
	due := time.Since(c.saved[e.key]) >= savedHomeEvery
	if due || c.closing {
		if len(c.saved) >= 4*homeCacheMaxEntries {
			clear(c.saved)
		}
		c.saved[e.key] = time.Now()
		delete(c.unsaved, e.key)
	} else {
		c.unsaved[e.key] = true
	}
	closing := c.closing
	c.mu.Unlock()
	if due || closing {
		s.writeSavedHome(e)
	}
}

func (s *Server) writeSavedHome(e *homeEntry) {
	c := s.homeCache()
	c.mu.Lock()
	user := *e.pr.User
	c.mu.Unlock()
	viewer, titles := user.ID, e.savedTitles
	var held []frontend.RatingKey
	if titles != "" && user.MaxContentRating != "" {
		var err error = frontend.ErrNotAvailable
		if holds := s.getHost().RatedAbove; holds != nil {
			held, err = holds(context.WithoutCancel(s.ctx), e.shows.titles, user.MaxContentRating)
		}
		if err != nil {
			titles = ""
		}
	}
	saved := savedHome{Version: savedHomeVersion, Hard: e.hard.authorization, Own: e.hard.own, Rights: e.savedRights, Layout: e.savedLayout, LayoutRows: e.layoutRows, KindItems: e.pluginItems, Titles: titles, Since: e.savedSince, Held: held,
		Body: string(e.body), Offset: e.offset, Total: e.total, BuiltAt: e.builtAt, Until: e.until, Rows: e.rows, Warm: e.warm, Section: e.section,
		Shows: savedHomeShows{Titles: e.shows.titles, Collections: e.shows.collections, Cards: e.shows.cards, Named: e.shows.named,
			LiveRows: e.shows.liveRows, Stored: e.shows.stored, Playable: e.shows.playable, UpNext: e.shows.upNext, Unknown: e.shows.unknown}}
	for _, row := range e.impressions {
		saved.Impressions = append(saved.Impressions, savedImpression{row.id, row.title, row.keys})
	}
	for _, airing := range e.shows.live {
		saved.Shows.Live = append(saved.Shows.Live, savedAiring{airing.channel, airing.start, airing.end, airing.card, airing.row})
	}
	doc, err := json.Marshal(saved)
	if err != nil {
		return
	}
	// As a whole: the names of the cards are in it three times. The column is text.
	var packed bytes.Buffer
	if err := writeGzip(&packed, doc); err != nil {
		return
	}
	if body := []byte(base64.StdEncoding.EncodeToString(packed.Bytes())); len(body) <= savedHomeMaxBytes {
		err = s.getHost().PersonalHomes.SavePersonalHome(context.WithoutCancel(s.ctx), savedHomeStore, viewer, savedHomeConfig(e.key), body)
	}
	if err != nil {
		s.log.Debug("Plex Home was not saved", "err", err)
	}
}

// saveLastHomes saves what has changed since it was saved, when the server ends.
func (s *Server) saveLastHomes() {
	c := s.homeCache()
	if c == nil {
		return
	}
	c.mu.Lock()
	var last []*homeEntry
	for key := range c.unsaved {
		if e := c.entries[key]; e != nil {
			last = append(last, e)
		}
	}
	clear(c.unsaved)
	c.mu.Unlock()
	for _, e := range last {
		s.writeSavedHome(e)
	}
}

// savedHomeEntry reads the screen of before the start, once for each app of a viewer. It
// is nil when there is none, or when something changed that says what the viewer may see.
func (s *Server) savedHomeEntry(r *http.Request, pr *Request, shape homeShape, now homeStamp) *homeEntry {
	store := s.getHost().PersonalHomes
	if store == nil || !savesHome(shape.route) || s.getHost().SavedPageInputs == nil {
		return nil
	}
	c := s.homeCache()
	c.mu.Lock()
	read, asked := c.restored[shape.key]
	if !asked {
		if len(c.restored) >= 4*homeCacheMaxEntries {
			clear(c.restored)
		}
		read = make(chan struct{})
		c.restored[shape.key] = read
	}
	c.mu.Unlock()
	if asked { // an app asks for its Home twice at the same time
		select {
		case <-read:
		case <-r.Context().Done():
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.entries[shape.key]
	}
	defer close(read)
	ctx := r.Context()
	raw, err := store.LoadPersonalHome(ctx, savedHomeStore, pr.User.ID, savedHomeConfig(shape.key))
	if err != nil || len(raw) == 0 {
		return nil
	}
	var saved savedHome
	if doc, err := unpackHome(raw); err != nil || json.Unmarshal(doc, &saved) != nil || saved.Version != savedHomeVersion {
		return nil
	}
	// Older channel cards may lack an expiry or carry an invalid Image
	// type, even on pages saved with a grid window. Rebuild only affected
	// pages, leaving other viewers' saved Homes warm.
	if len(saved.Shows.Live) > 0 && (strings.Contains(saved.Body, `"type":"logo"`) || strings.Contains(saved.Body, ` type="logo"`)) {
		return nil
	}
	for _, airing := range saved.Shows.Live {
		if airing.Start == 0 && airing.End == 0 {
			return nil
		}
	}
	rights, layout := s.savedHomeInputs(ctx, pr)
	if rights == "" || rights != saved.Rights || saved.Own != now.own {
		s.log.DebugContext(ctx, "the saved Plex Home is not shown", "why", "rights")
		return nil
	}
	body := []byte(saved.Body)
	hard := homeStamp{authorization: savedHomeStamp(saved.Hard, now.authorization, layout == saved.Layout), own: now.own, rights: now.rights, access: now.access,
		recommendations: now.recommendations, sectionCatalogue: now.sectionCatalogue, kindSync: now.kindSync}
	if hard.titles = now.titles; now.titles != "" {
		same := s.titlesAsSaved(ctx, pr, &saved)
		if !same {
			hard.titles = "saved" // every title is asked for again
		}
		s.log.InfoContext(ctx, "the Plex Home of before the start, for a viewer with limits", "titles", len(saved.Shows.Titles), "unchanged", same)
	}
	if slices.Contains(changedHomeInputs(hard, now, false), "setting limits") {
		hard.access = "saved" // likewise
	}
	e := &homeEntry{key: shape.key, route: shape.route, build: shape.build, hard: hard, saved: true, opened: &homeOpened{layout: layout != saved.Layout}, layoutRows: saved.LayoutRows, body: body, gz: gzipBody(body), offset: saved.Offset, total: saved.Total,
		builtAt: saved.BuiltAt, usedAt: time.Now(), until: saved.Until, outcome: homeComplete, pluginItems: saved.KindItems, rows: saved.Rows, warm: saved.Warm, section: saved.Section,
		scope: frontend.SectionHubScopeFrom(ctx), smallHost: frontend.SmallHostHomeRead(ctx), savedRights: saved.Rights, savedLayout: saved.Layout, savedTitles: saved.Titles, savedSince: saved.Since,
		shows: homeShows{titles: saved.Shows.Titles, collections: saved.Shows.Collections, cards: saved.Shows.Cards, named: saved.Shows.Named,
			liveRows: saved.Shows.LiveRows, stored: saved.Shows.Stored, playable: saved.Shows.Playable, upNext: saved.Shows.UpNext, unknown: saved.Shows.Unknown, collected: true}}
	for _, row := range saved.Impressions {
		e.impressions = append(e.impressions, homeImpression{row.ID, row.Title, row.Keys})
	}
	for _, airing := range saved.Shows.Live {
		e.shows.live = append(e.shows.live, homeAiring{airing.Channel, airing.Start, airing.End, airing.Card, airing.Row})
	}
	e.tmpl, e.pr = detachedTemplate(r, pr)
	if s.keepHome(ctx, e) != "" {
		return nil
	}
	return e
}

// homeOpened is how a saved screen was shown since the start.
type homeOpened struct {
	layout bool          // the owner has saved another layout since it was built
	first  atomic.Int64  // when
	waited atomic.Int64  // when a new one was waited for in vain
	short  atomic.Uint64 // the epoch, plus one, of a new one that could not take its place
}

const (
	// homeSameOpening is how long after the first showing a request is of the same opening:
	// some apps ask twice.
	homeSameOpening = 3 * time.Second
	// homeWaitAgain is how long nobody waits after a wait that brought nothing.
	homeWaitAgain = time.Minute
	// homeSavedWhole is how long after its first showing a saved screen stays because the
	// new one lacks a row that is still being made, which can take hours after an update.
	// The other rows would be old for as long.
	homeSavedWhole = 5 * time.Minute
)

func (o *homeOpened) show() {
	if o != nil {
		o.first.CompareAndSwap(0, time.Now().UnixNano())
	}
}

func (o *homeOpened) wait() {
	if o != nil {
		o.waited.Store(time.Now().UnixNano())
	}
}

// again reports that Home was opened before, and not just now.
func (o *homeOpened) again() bool {
	first := o.first.Load()
	return first != 0 && time.Since(time.Unix(0, first)) >= homeSameOpening
}

// longAgo reports that it was first shown homeSavedWhole ago.
func (o *homeOpened) longAgo() bool {
	if o == nil {
		return false
	}
	first := o.first.Load()
	return first != 0 && time.Since(time.Unix(0, first)) >= homeSavedWhole
}

// rowsReady reports that the screen built behind this one lacked rows, and that more are
// ready since. That is counted for the whole server and moves all the time after an update,
// so it is believed once a minute.
func (o *homeOpened) rowsReady() bool {
	short := o.short.Load()
	return short != 0 && short != frontend.HomeWorkEpoch()+1 && time.Since(time.Unix(0, o.waited.Load())) >= homeWaitAgain
}

// oldLayout reports a saved screen with a layout that the owner has changed since.
func (e *homeEntry) oldLayout() bool { return e.opened != nil && e.opened.layout }

// layoutRows asks what the layout has now for the rows of a screen.
func (s *Server) layoutRows(ctx context.Context, pr *Request, rows []string) (names map[string]string, layout string) {
	source := s.getHost().ShownRows
	if source == nil {
		return nil, ""
	}
	ids := make([]string, len(rows))
	for i, id := range rows {
		ids[i] = producerRowID(id)
	}
	of, layout := source(ctx, pr.User, ids)
	names = make(map[string]string, len(rows))
	for i, id := range rows {
		if name := of[ids[i]]; name != "" {
			names[id] = name
		}
	}
	return names, layout
}

func producerRowID(id string) string {
	if id = rowHubID(id); id == movedContinueHubID {
		return "home.continue"
	}
	return id
}

// offLayout names the rows of a stored screen that are not on the layout now as they were.
func (s *Server) offLayout(ctx context.Context, pr *Request, e *homeEntry) map[string]bool {
	names, layout := s.layoutRows(reqmemo.With(reqmemo.Detach(ctx)), pr, e.rows)
	if layout == e.savedLayout {
		return nil // what is counted as such is mostly another title in a collection
	}
	off := map[string]bool{}
	for _, id := range e.rows {
		if name := names[id]; name == "" || name != e.layoutRows[id] {
			off[id] = true
		}
	}
	return off
}

func unpackHome(raw []byte) ([]byte, error) {
	r, err := gzip.NewReader(base64.NewDecoder(base64.StdEncoding, bytes.NewReader(raw)))
	if err != nil {
		return nil, err
	}
	defer r.Close()
	doc, err := io.ReadAll(io.LimitReader(r, savedHomeMaxDoc+1))
	if err == nil && len(doc) > savedHomeMaxDoc {
		err = frontend.ErrNotAvailable
	}
	return doc, err
}

// savedHomeStamp is the stamp of a saved screen with the counters of this start. What the
// database counts stays as it was: it tells what the viewer has done since.
func savedHomeStamp(saved, now string, sameLayout bool) string {
	current := map[string]string{}
	for part := range strings.SplitSeq(now, "\x1f") {
		name, value, _ := strings.Cut(part, "\x1e")
		current[name] = value
	}
	var out strings.Builder
	for part := range strings.SplitSeq(saved, "\x1f") {
		name, value, found := strings.Cut(part, "\x1e")
		if !found {
			continue
		}
		if counted, ok := current[name]; ok && (slices.Contains(countedHomeInputs, name) || name == "rights") {
			value = counted
			if name == "layout" && !sameLayout {
				value += " changed"
			}
		}
		if name == "titles" {
			continue
		}
		out.WriteString(homeStampPart(name, value))
	}
	return out.String()
}
