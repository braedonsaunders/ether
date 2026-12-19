package personalize

import (
	"container/list"
	"context"
	"fmt"
	"hash/fnv"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

// Cross-surface dedupe. A Movies or TV Shows page (with DedupeHome on, the
// default) never repeats what the viewer's Home leads with in the same
// context: the titles in the first rows a person actually sees there, and
// the Home's own seeded rows (the same Because-you-watched seed, the same
// person). Each served Home records it from its own assembly and the same
// layout pass the front end runs, so a library page reads it without
// assembling Home: deterministic, and a fixed in-memory lookup.

// Home lead window: the first leadRows rows of the Home as arranged for
// its layout, and the first leadItems titles of each.
const (
	leadRows  = 6
	leadItems = 10
)

// homeLead is what the Home leads with.
type homeLead struct {
	keys map[core.RatingKey]bool // taste keys (episodes fold onto shows)
	rows map[string]bool         // lead row ids without the screen prefix
	// same holds, for every row visible anywhere on the Home, the titles
	// it shows there: a section's copy of the same row (New & Noteworthy,
	// Trending) never opens with them either.
	same map[string]map[core.RatingKey]bool
	sig  uint64
}

// holds reports whether a title is held back from a section row.
func (l *homeLead) holds(rowID string, k core.RatingKey) bool {
	return l.keys[k] || l.same[rowID][k]
}

type homeLeadReadKey struct{}

// noHomeLead is the lead of a context with no recorded Home: nothing is
// held back. It is a real value, never nil, so every reader can index it.
func noHomeLead() *homeLead {
	return &homeLead{keys: map[core.RatingKey]bool{}, rows: map[string]bool{}, same: map[string]map[core.RatingKey]bool{}}
}

// homeLeadFor returns the Home lead for a section request. It is never nil.
//
// A client's section request reads the lead its viewer's served Home
// recorded (rememberHomeLead) and never assembles Home itself. Assembling
// it here ran Home's whole preparation (owner rows, playlists, plugin
// shelves, Continue Watching) inside every library page, so a library
// page's statements and rows grew with the Home (#1688). When no Home was
// recorded for the viewer (or only an old one), this request starts one
// background Home build for its context and does not wait for it; the
// viewer's next library page dedupes.
//
// An owner preview (wait) still assembles the Home for the same viewer
// and context (memoised, or the draft layout), arranged in Home order.
func (e *Engine) homeLeadFor(ctx context.Context, user *core.User, hc core.HubContext, limit int, wait bool, allow func(context.Context, *core.User, *core.Title) bool) *homeLead {
	hhc := hc
	hhc.SectionID, hhc.Tab, hhc.HomeScoped = 0, "", false
	if !wait {
		lead, refresh := e.storedHomeLead(ctx, user, hhc, allow != nil)
		if refresh {
			e.buildHomeLead(ctx, user, hhc, allow)
		}
		return lead
	}
	ctx = context.WithValue(core.WithCatalogViewer(ctx, user), homeLeadReadKey{}, true)
	p := e.homeWithPolicy(ctx, user, hhc, "", limit, wait, allow)
	rows := arrangePage(p.Rows, e.planFor(ctx, userID(user), surfHome), userID(user), hhc, legacyHomePicks)
	return leadFromRows(rows, min(limit, leadItems))
}

// leadKey is the context a Home lead belongs to: the viewer, the app, the
// viewer policy pass and the request context a Home layout arranges by.
type leadKey struct {
	leadGroup
	bucket   string // Home day part and weekday or weekend
	device   string
	product  string
	platform string
	client   string
	day      int
}

// leadGroup is the part of a lead's context a library page must match:
// the viewer, the app and the viewer policy pass. A restricted viewer's
// page never reads an unrestricted Home's lead, or the reverse. The rest
// of leadKey only makes a lead more precise.
type leadGroup struct {
	user   int64
	app    string
	policy bool
}

type storedLead struct {
	key  leadKey
	lead *homeLead
	at   time.Time
}

// leadStore holds what each viewer's served Home leads with, guarded by
// Engine.memoMu. It lives in this process's memory: in a cluster each
// node dedupes against the Homes it served or built itself, and a page on
// another node falls back to building that viewer's Home once there.
type leadStore struct {
	order  *list.List // *storedLead, most recently stored first
	byKey  map[leadKey]*list.Element
	latest map[leadGroup]*list.Element // the group's most recently stored lead
	// building marks contexts with a background Home build running.
	building map[leadKey]bool
}

// leadTTL is how long a recorded lead counts as current. An older lead
// still dedupes the page that reads it, and that read rebuilds it in the
// background. A new Home visit in the same context replaces it.
const leadTTL = 6 * time.Hour

// leadMaxEntries bounds the recorded leads (one per viewer and context).
// When it is full the least recently stored lead makes room.
const leadMaxEntries = 4096

func (s *leadStore) put(key leadKey, lead *homeLead, at time.Time) {
	if s.order == nil {
		s.order, s.byKey, s.latest = list.New(), map[leadKey]*list.Element{}, map[leadGroup]*list.Element{}
	}
	if el, ok := s.byKey[key]; ok {
		el.Value = &storedLead{key: key, lead: lead, at: at}
		s.order.MoveToFront(el)
		s.latest[key.leadGroup] = el
		return
	}
	for s.order.Len() >= leadMaxEntries {
		s.evict(s.order.Back())
	}
	el := s.order.PushFront(&storedLead{key: key, lead: lead, at: at})
	s.byKey[key] = el
	s.latest[key.leadGroup] = el
}

// evict drops a lead. The list is in store order and every store moves its
// lead to the front, so a group's latest lead is its front-most one: when
// that is the oldest entry left, it is the group's only entry.
func (s *leadStore) evict(el *list.Element) {
	ent := el.Value.(*storedLead)
	s.order.Remove(el)
	delete(s.byKey, ent.key)
	if s.latest[ent.key.leadGroup] == el {
		delete(s.latest, ent.key.leadGroup)
	}
}

// get returns the lead for key: the exact context's lead while it is
// current, else the group's most recent lead (another day part, day or
// device). refresh reports when the lead it returns is missing or older
// than leadTTL, so the caller rebuilds this context's Home.
func (s *leadStore) get(key leadKey, now time.Time) (lead *homeLead, refresh bool) {
	if el, ok := s.byKey[key]; ok {
		if ent := el.Value.(*storedLead); now.Sub(ent.at) < leadTTL {
			return ent.lead, false
		}
	}
	el, ok := s.latest[key.leadGroup]
	if !ok {
		return nil, true
	}
	ent := el.Value.(*storedLead)
	return ent.lead, now.Sub(ent.at) >= leadTTL
}

func (e *Engine) homeLeadKey(ctx context.Context, user *core.User, hc core.HubContext, policy bool) leadKey {
	hc.SectionID = 0
	return leadKey{leadGroup: leadGroup{user: userID(user), app: core.LiveApp(ctx), policy: policy}, bucket: hc.Bucket(), device: hc.Device,
		product: hc.Product, platform: hc.Platform, client: hc.ClientID, day: dayOf(hc.Now, e.loc)}
}

// rememberHomeLead records what a served Home leads with, from the rows it
// assembled, arranged in Home order and cut to the cards it requested.
func (e *Engine) rememberHomeLead(ctx context.Context, user *core.User, hc core.HubContext, pl *pagePlan, rows []core.HomeRow, limit int, policy bool) {
	if limit <= 0 {
		limit = libraryCardWindow
	}
	arranged := arrangePage(slices.Clone(rows), pl, userID(user), hc, legacyHomePicks)
	lead := leadFromRows(arranged, min(limit, leadItems))
	key := e.homeLeadKey(ctx, user, hc, policy)
	now := e.now()
	e.memoMu.Lock()
	defer e.memoMu.Unlock()
	e.leads.put(key, lead, now)
}

// storedHomeLead returns the lead a library page in this context dedupes
// against, never nil: the viewer's served Home in the same context, else
// their latest one under the same app and policy, else no lead. refresh
// reports that this context's Home should be built in the background.
func (e *Engine) storedHomeLead(ctx context.Context, user *core.User, hc core.HubContext, policy bool) (lead *homeLead, refresh bool) {
	key := e.homeLeadKey(ctx, user, hc, policy)
	e.memoMu.Lock()
	lead, refresh = e.leads.get(key, e.now())
	if refresh && e.leads.building[key] {
		refresh = false // one build per context at a time
	}
	e.memoMu.Unlock()
	if lead == nil {
		lead = noHomeLead()
	}
	return lead, refresh
}

// buildHomeLead assembles the viewer's Home for hc in the background, once
// per context at a time, so the served Home records its lead. The library
// request that asked for it does not wait. Building Home on a library
// page's behalf is on-demand work: only a page that needed the lead and
// found none (or an old one) starts it.
func (e *Engine) buildHomeLead(ctx context.Context, user *core.User, hc core.HubContext, allow func(context.Context, *core.User, *core.Title) bool) {
	key := e.homeLeadKey(ctx, user, hc, allow != nil)
	e.memoMu.Lock()
	if e.leads.building[key] {
		e.memoMu.Unlock()
		return
	}
	if e.leads.building == nil {
		e.leads.building = map[leadKey]bool{}
	}
	e.leads.building[key] = true
	e.memoMu.Unlock()
	done := func() {
		e.memoMu.Lock()
		delete(e.leads.building, key)
		e.memoMu.Unlock()
	}
	var u core.User
	if user != nil {
		u = *user
	}
	e.mu.Lock()
	closed := e.closed
	if !closed {
		e.work.Add()
		e.wg.Go(func() {
			defer e.work.Done()
			defer done()
			work, cancel := detachedHomeContext(ctx, e.ctx, e.opts.BuildTimeout)
			defer cancel()
			e.homeWithPolicy(work, &u, hc, "", libraryCardWindow, false, allow)
		})
	}
	e.mu.Unlock()
	if closed {
		done()
	}
}

// detachedHomeContext carries a library request's values (its app, viewer
// and visibility policy, which the Home must be built under) into a
// background Home build that outlives the request and stops with the
// engine or after timeout. Everything the request reports into
// (skipped-title and preview diagnostics, pending-work and partial-response
// marks, cache expiry, its request memo and its statement statistics) is
// replaced, so the build never writes to a finished or concurrent
// response and its statements never show as the library page's work.
func detachedHomeContext(req, engine context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(req), timeout)
	stop := context.AfterFunc(engine, cancel)
	ctx = core.WithRowPreviewObserver(ctx, nil)
	ctx = core.WithHomeWorkPending(ctx, func() {})
	ctx = context.WithValue(ctx, pageFallbackObserverKey{}, (*atomic.Bool)(nil))
	ctx = context.WithValue(ctx, pageDiagnosticsKey{}, new([]core.HomeRow))
	ctx, _ = responseexpiry.Track(ctx, nil)
	ctx = store.WithoutCatalogueRead(store.DetachQueryStats(reqmemo.With(ctx)))
	return store.WithBackgroundDB(ctx), func() {
		stop()
		cancel()
	}
}

// leadFromRows collects the lead from arranged Home rows.
func leadFromRows(rows []core.HomeRow, items int) *homeLead {
	l := &homeLead{keys: map[core.RatingKey]bool{}, rows: map[string]bool{}, same: map[string]map[core.RatingKey]bool{}}
	seen := 0
	for _, r := range rows {
		if r.Hidden {
			continue
		}
		if discoveryPriority(r.Kind) >= 5 {
			seen++
		}
		if !behaviorForRowSource(r.Source).participatesInLead {
			continue // Continue Watching: in-progress titles never recur as picks
		}
		id := strings.TrimPrefix(r.HubID, "home.")
		same := map[core.RatingKey]bool{}
		for i, t := range r.Items {
			if i >= items {
				break
			}
			same[tasteKey(t.Key)] = true
			if seen <= leadRows {
				l.keys[tasteKey(t.Key)] = true
			}
		}
		l.same[id] = same
		if seen <= leadRows {
			l.rows[id] = true
		}
	}
	h := fnv.New64a()
	keys := make([]int64, 0, len(l.keys))
	for k := range l.keys {
		keys = append(keys, int64(k))
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	for _, k := range keys {
		_, _ = h.Write([]byte(strconv.FormatInt(k, 36) + ","))
	}
	ids := make([]string, 0, len(l.same))
	for id := range l.same {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		lead := "-"
		if l.rows[id] {
			lead = "+"
		}
		_, _ = h.Write([]byte(lead + id + ":"))
		ks := make([]int64, 0, len(l.same[id]))
		for k := range l.same[id] {
			ks = append(ks, int64(k))
		}
		sort.Slice(ks, func(i, j int) bool { return ks[i] < ks[j] })
		for _, k := range ks {
			_, _ = h.Write([]byte(strconv.FormatInt(k, 36) + ","))
		}
		_, _ = h.Write([]byte(";"))
	}
	l.sig = h.Sum64() | 1 // never 0, which means "no dedupe"
	return l
}

// holdBackHomeLead splits a ranked row into the titles it may lead with
// and the Home lead's titles it holds back. A row the exclusion would
// leave too thin is demoted instead (surfaceMult): it keeps the held
// titles, after all of its own (demoted = true). A row left with almost
// nothing of its own would only repeat the Home and is dropped (unless the
// owner placed it or set it to Always).
func (a *assembly) holdBackHomeLead(c *candRow, items []candItem) (kept, held []candItem, demoted bool) {
	if a.lead == nil || len(a.lead.keys) == 0 && len(a.lead.same[c.id]) == 0 || !behaviorForRowSource(c.source).participatesInLead {
		return items, nil, false
	}
	// Resume rows, ranked charts and favorites keep their source order.
	if a.dedupeExempt(c) {
		return items, nil, false
	}
	if c.kind == KindNewReleases || c.kind == KindTrending {
		for _, it := range items {
			if a.lead.holds(c.id, tasteKey(it.t.Key)) {
				held = append(held, it)
			} else {
				kept = append(kept, it)
			}
		}
		if len(held) == 0 || len(kept) == 0 {
			return items, nil, false
		}
		return kept, held, true
	}
	if a.demoted == nil {
		a.demoted = map[*candRow]bool{}
	}
	if a.held == nil {
		a.held = map[*candRow][]core.RatingKey{}
	}
	kept = make([]candItem, 0, len(items))
	var visible []core.RatingKey
	cap := a.rowCap(c)
	for i, it := range items {
		if a.lead.holds(c.id, tasteKey(it.t.Key)) {
			held = append(held, it)
			if i < cap {
				visible = append(visible, it.t.Key)
			}
			continue
		}
		kept = append(kept, it)
	}
	if len(held) == 0 {
		return items, nil, false
	}
	thin, empty := max(c.minItems, 4), 2
	if c.minItems <= 1 || smallPersonalRow(c.kind) {
		thin, empty = 1, 1 // rows that are fine with one title (new seasons)
	}
	if len(kept) < thin {
		hubID := a.hubID(c)
		if len(kept) < empty && !smallPersonalRow(c.kind) && !a.ownerPlaced(c, hubID) && !a.ownerAlways(c, hubID) {
			// Nothing of its own to lead with: the page would only repeat
			// the Home's row.
			a.observeHomeOverlap(c, held)
			return nil, nil, false
		}
		a.demoted[c] = true
		return kept, held, true
	}
	a.observeHomeOverlap(c, held)
	a.held[c] = visible
	return kept, nil, false
}

// countHeld counts the distinct Home-lead titles kept off rows that made
// it onto the page (core.HomePreview.HomeDeduped).
func (a *assembly) countHeld(out []core.HomeRow) {
	on := map[string]bool{}
	for _, r := range out {
		on[r.HubID] = true
	}
	keys := map[core.RatingKey]bool{}
	for c, ks := range a.held {
		if !on[a.hubID(c)] {
			continue
		}
		for _, k := range ks {
			keys[k] = true
		}
	}
	a.homeDeduped = len(keys)
}

type appPageKeysOnlyKey struct{}

// AppPageKeysOnly reports when the caller uses the rendered row identities
// solely to deduplicate titles from the library's Recently Added feed.
func AppPageKeysOnly(ctx context.Context) bool {
	keysOnly, _ := ctx.Value(appPageKeysOnlyKey{}).(bool)
	return keysOnly
}

// recentlyAddedHomeKeys finds the Home titles to skip before picking
// the library's recency window.
func (e *Engine) recentlyAddedHomeKeys(ctx context.Context, user *core.User, hc core.HubContext, pl *pagePlan) map[core.RatingKey]bool {
	if pl.key == core.PageHome || !pl.skipHome() || e.opts.AppPageRows == nil {
		return nil
	}
	hc.SectionID = 0
	ctx = context.WithValue(core.WithRowPreviewObserver(ctx, nil), appPageKeysOnlyKey{}, true)
	home, ok, err := e.opts.AppPageRows(ctx, user, core.PageHome, hc, libraryCardWindow)
	if !ok || err != nil {
		return nil
	}
	keys := make(map[core.RatingKey]bool)
	for i, row := range home {
		kind, _ := sourceOf(row.HubID, row.Kind)
		utility := kind == KindContinue || kind == KindRecentlyAdded
		if row.Hidden || (i >= leadRows && !utility) {
			continue
		}
		items := row.Items
		if !utility {
			items = items[:min(leadItems, len(items))]
		}
		for _, title := range items {
			keys[title.Key] = true
		}
	}
	return keys
}

// Frontends that supply an already bounded feed still use the same overlap
// rule. Their producer may have removed the overlaps before taking its limit.
func (e *Engine) skipHomeUtilityTitles(ctx context.Context, user *core.User, hc core.HubContext, pl *pagePlan, rows []core.HomeRow) []core.HomeRow {
	if !slices.ContainsFunc(rows, func(r core.HomeRow) bool {
		return r.Kind == KindRecentlyAdded && len(r.Items) > 0
	}) {
		return rows
	}
	keys := e.recentlyAddedHomeKeys(ctx, user, hc, pl)
	if len(keys) == 0 {
		return rows
	}
	observe := core.ObserveSkippedRowTitles(ctx)
	for i, row := range rows {
		if row.Kind != KindRecentlyAdded || len(row.Items) == 0 {
			continue
		}
		kept := slices.DeleteFunc(slices.Clone(row.Items), func(t core.Title) bool {
			if keys[t.Key] && observe != nil {
				observe(row.HubID, t, "home_overlap", "")
			}
			return keys[t.Key]
		})
		if len(kept) == len(row.Items) {
			continue
		}
		removed := len(row.Items) - len(kept)
		row.Items, row.Hub.Items = kept, kept
		row.Hub.ItemCount = max(0, row.Hub.ItemCount-removed)
		if len(kept) == 0 {
			row.EmptyReason, row.EmptyCount = "home-overlap", removed
			row.HiddenCode = row.EmptyReason
			row.HiddenReason = fmt.Sprintf("All %d titles already show on Home.", removed)
		} else if len(kept) < min(recentlyAddedMinItems, len(kept)+removed) {
			row.EmptyReason, row.EmptyCount, row.MinimumCount = "minimum-size", len(kept), recentlyAddedMinItems
			row.HiddenCode, row.HiddenReason = row.EmptyReason, "No titles right now"
		}
		rows[i] = row
	}
	return rows
}
