package plex

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// Plex Home (/hubs, /hubs/promoted, /hubs/sections/{id}) is served from
// memory. A screen is built once per viewer and request shape, encoded, and
// stamped with the viewer's revision (frontend.HomeRevision: watch state,
// playlists, watchlist, favorites, exclusions, plus the policy epoch for a
// restricted viewer), the viewer's effective policy, the owner's settings
// and the Home layout. A
// request whose stamp matches is answered from the stored bytes with one
// revision read, whatever the library size; a different stamp is rebuilt on
// the request, so Continue Watching and policy changes are never late.
// Shared inputs (catalogue writes, the epoch for unrestricted viewers, the
// daypart, age) refresh the screen behind the response, one background
// build at a time. The key includes the viewer and the client's rendering
// and shelf scope so each device receives links it can open.
const (
	homeCacheMaxEntries = 256
	homeCacheMaxBytes   = 48 << 20
	// homeRefreshAfter: a screen this old is served and rebuilt behind it.
	homeRefreshAfter = time.Minute
	// homeProvisionalRefresh: after this long the next use of a provisional
	// screen asks for a refresh.
	homeProvisionalRefresh = 5 * time.Second
	// homeMaxStale: rebuild on the request if a refresh is not already running.
	homeMaxStale = 30 * time.Minute
	// homeRefreshQueue bounds pending background rebuilds; one runs at a time.
	homeRefreshQueue   = 64
	homeRefreshTimeout = 30 * time.Second
)

type homeOutcome uint8

// Outcomes are ordered so a section failure takes precedence over provisional rows.
const (
	homeComplete homeOutcome = iota
	homeEmpty
	homeProvisional
	homeFailed
)

// homeBuild is one built Home screen. A failed recommendation read can
// still produce fallback rows. err is reserved for errors sent to clients.
type homeBuild struct {
	err error
	mc  *model.MediaContainer
	// served is the recommender's view of the written rows (impressions).
	served map[string]frontend.Hub
	// section is the personalization context's section (0 = Home).
	section     int
	outcome     homeOutcome
	pluginItems bool
	skipCache   bool
}

type homeBuildFunc func(ctx context.Context, r *http.Request) homeBuild

type homeEntry struct {
	key         string
	route       string
	hard        homeStamp
	soft        string
	body, gz    []byte
	offset      *int
	total       *int
	size        int64
	builtAt     time.Time
	until       time.Time
	checks      responseexpiry.Checks
	usedAt      time.Time
	outcome     homeOutcome
	generation  uint64
	pluginItems bool
	impressions []homeImpression
	warm        frontend.RatingKey
	section     int
	smallHost   bool
	scope       frontend.SectionHubScope
	build       homeBuildFunc
	tmpl        *http.Request // the latest request of this shape, detached
	pr          Request
	pending     bool // refresh template without a reusable response
	queued      bool
	flight      *homeFlight
}

type homeFlight struct {
	hard homeStamp
}

type homeCache struct {
	mu         sync.Mutex
	entries    map[string]*homeEntry
	bytes      int64
	generation uint64
	queue      chan string
}

func newHomeCache() *homeCache {
	return &homeCache{entries: map[string]*homeEntry{}, queue: make(chan string, homeRefreshQueue)}
}

// serveHome answers a Home route from the viewer's cached screen, or builds,
// writes and stores it.
func (s *Server) serveHome(w http.ResponseWriter, r *http.Request, route string, build homeBuildFunc) {
	if r.Method == http.MethodGet {
		s.refreshLiveFavorites(r)
	}
	ctx := withHomeRowBudget(r.Context())
	if !reqmemo.Active(ctx) {
		ctx = reqmemo.With(ctx)
	}
	r = r.WithContext(ctx)
	pr := FromContext(ctx)
	w.Header().Add("Vary", "X-Plex-Language, X-Plex-Accept-Language, Accept-Language")
	head := r.Method == http.MethodHead
	smallHost := frontend.SmallHostHomeRead(ctx)
	uncached := func() {
		if head {
			s.writeHomeHead(w, r)
			return
		}
		s.writeHomeBuild(w, r, s.buildHomeScreen(r, build))
	}
	if s.homeCache() == nil || pr == nil || pr.User == nil || s.liveSessionOnClient(pr) {
		uncached()
		return
	}
	rev, ok, err := s.homeRevision(ctx, pr.User)
	if !ok || err != nil {
		uncached()
		return
	}
	key := s.homeKey(route, r, pr)
	hard, soft := s.homeStamps(ctx, pr, rev, route)
	c := s.homeCache()
	now := time.Now()
	c.mu.Lock()
	e := c.entries[key]
	valid := e != nil && !e.pending && e.hard.matches(hard, e.pluginItems) && responseexpiry.Valid(e.until, s.now())
	if valid && len(e.checks) != 0 {
		c.mu.Unlock()
		valid = e.checks.Valid(ctx)
		c.mu.Lock()
		valid = valid && c.entries[key] == e && responseexpiry.Valid(e.until, s.now())
	}
	if valid {
		age := now.Sub(e.builtAt)
		refreshing := e.flight != nil && e.flight.hard == hard
		sectionChanged := isSectionHome(route) && rev.ScopedSectionHubs && e.soft != soft
		if smallHost || age < homeMaxStale || refreshing || sectionChanged {
			e.usedAt = now
			if !head {
				e.tmpl, e.pr = detachedTemplate(r, pr)
				e.smallHost = smallHost
			}
			stale := e.soft != soft || age >= homeRefreshAfter || e.outcome == homeProvisional && age >= homeProvisionalRefresh
			body, gz, offset, total := e.body, e.gz, e.offset, e.total
			impressions, warm, section := e.impressions, e.warm, e.section
			c.mu.Unlock()
			if head {
				s.writeBody(w, r, http.StatusOK, body, gz, offset, total)
				return
			}
			if stale && !refreshing {
				s.queueHomeRefresh(key, e)
			}
			s.writeBody(w, r, http.StatusOK, body, gz, offset, total)
			s.recordCompactImpressions(pr, s.hubContext(pr, section), impressions)
			s.warmKey(ctx, pr, warm)
			return
		}
	}
	if head {
		c.mu.Unlock()
		s.writeHomeHead(w, r)
		return
	}
	c.generation++
	generation := c.generation
	c.mu.Unlock()
	buildCtx, expiry, cacheable := s.getHost().TrackBrowseExpiry(withSectionHubGateRevision(ctx, rev))
	r = r.WithContext(buildCtx)
	b := s.buildHomeScreen(r, build)
	if b.err != nil {
		writePluginShelfError(w, b.err)
		return
	}
	tmpl, prc := detachedTemplate(r, pr)
	entry := homeEntry{key: key, route: route, hard: hard, soft: soft,
		generation: generation, smallHost: smallHost, scope: frontend.SectionHubScopeFrom(ctx), build: build, tmpl: tmpl, pr: prc, pluginItems: b.pluginItems}
	if homeRowsPartial(ctx) {
		s.schedulePendingHome(ctx, entry)
	}
	entry.until, entry.checks = expiry.Until(), expiry.Checks()
	e, err = s.prepareHomeEntry(r, b, entry)
	if err != nil {
		s.log.Error("encode response", "path", r.URL.Path, "err", err)
		writeHTTPError(w, http.StatusInternalServerError)
		return
	}
	publishHomePartial(r, e.body)
	if b.skipCache || b.outcome == homeFailed {
		w.Header().Set("Cache-Control", "no-store")
	}
	s.collectHomeEntryFacts(r, b, e)
	// Publish before the response can reach another device and before browse
	// prewarming or impression recording schedules follow-up work.
	if !b.skipCache && cacheable {
		s.storeHome(ctx, e)
	}
	s.writeBody(w, r, http.StatusOK, e.body, e.gz, e.offset, e.total)
	s.recordCompactImpressions(pr, s.hubContext(pr, e.section), e.impressions)
	s.warmKey(ctx, pr, e.warm)
}

// prepareHomeEntry encodes and stamps a screen for either publication path.
func (s *Server) prepareHomeEntry(r *http.Request, b homeBuild, e homeEntry) (*homeEntry, error) {
	body, err := s.encodeResponse(r, b.mc)
	if err != nil {
		return nil, err
	}
	e.body, e.gz = body, gzipBody(body)
	e.offset, e.total = b.mc.Offset, b.mc.TotalSize
	e.builtAt = time.Now()
	e.usedAt = e.builtAt
	e.outcome, e.pluginItems, e.section = b.outcome, b.pluginItems, b.section
	if e.outcome == homeComplete && len(b.mc.Hub) == 0 {
		e.outcome = homeEmpty
	}
	return &e, nil
}

func (s *Server) collectHomeEntryFacts(r *http.Request, b homeBuild, e *homeEntry) {
	e.impressions = s.impressionHubs(r.Context(), FromContext(r.Context()), b.mc.Hub, b.served)
	e.warm, _ = firstBrowseWarmKey(b.mc.Hub)
}

// A HEAD probe can send representation headers without producing the
// representation. Content-Length and paging headers require a built screen.
func (s *Server) writeHomeHead(w http.ResponseWriter, r *http.Request) {
	pr := FromContext(r.Context())
	if pr.versionErr != nil {
		writeHTTPError(w, http.StatusServiceUnavailable)
		return
	}
	h := w.Header()
	h.Set("Content-Type", pr.Format.ContentType())
	if h.Get("Cache-Control") == "" {
		h.Set("Cache-Control", "no-cache")
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Server) homeRevision(ctx context.Context, viewer *frontend.User) (frontend.HomeRevision, bool, error) {
	if viewer == nil {
		return s.exp().HomeRevision(ctx, nil)
	}
	type snapshot struct {
		revision  frontend.HomeRevision
		supported bool
	}
	value, err := reqmemo.Do(ctx, fmt.Sprintf("plex:home-revision:%p:%d:%d", s, viewer.ID, frontend.SectionHubScopeFrom(ctx).Library), func() (snapshot, error) {
		revision, supported, err := s.exp().HomeRevision(ctx, viewer)
		return snapshot{revision, supported}, err
	})
	return value.revision, value.supported, err
}

type homePluginReadKey struct{}

// A plugin sync invalidates screens whose contents came from plugin items.
func markHomePluginRead(ctx context.Context) {
	if read, ok := ctx.Value(homePluginReadKey{}).(*atomic.Bool); ok {
		read.Store(true)
	}
}

func (s *Server) buildHomeScreen(r *http.Request, build homeBuildFunc) homeBuild {
	var read atomic.Bool
	ctx := context.WithValue(s.exp().NoProviderWait(r.Context()), homePluginReadKey{}, &read)
	b := build(ctx, r.WithContext(ctx))
	b.pluginItems = read.Load()
	b.skipCache = b.skipCache || homeRowsPartial(ctx)
	if b.err != nil {
		return b
	}
	for _, h := range b.mc.Hub {
		for _, item := range h.Metadata {
			if key, err := frontend.ParseRatingKey(item.RatingKey); err == nil && key.IsPluginKey() {
				b.pluginItems = true
			}
		}
	}
	return b
}

// writeHomeBuild writes an uncached build exactly as the handler always did.
func (s *Server) writeHomeBuild(w http.ResponseWriter, r *http.Request, b homeBuild) {
	if b.err != nil {
		writePluginShelfError(w, b.err)
		return
	}
	if b.skipCache || b.outcome == homeFailed {
		w.Header().Set("Cache-Control", "no-store")
	}
	pr := FromContext(r.Context())
	s.write(w, r, b.mc)
	s.recordImpressions(r.Context(), pr, s.hubContext(pr, b.section), b.mc.Hub, b.served)
	s.warmBrowseLink(r.Context(), pr, b.mc.Hub)
}

// liveSessionOnClient reports a live playback session of this viewer on
// this client: its rows render the session's probed media, so they are
// built fresh and not stored.
func (s *Server) liveSessionOnClient(pr *Request) bool {
	if s.playback() == nil || pr.ClientID == "" {
		return false
	}
	for _, ps := range s.playback().Sessions() {
		if ps != nil && ps.UserID == pr.User.ID && ps.ClientID == pr.ClientID {
			return true
		}
	}
	return false
}

// homeKey includes the request scope used by shelf generation links,
// along with the route, query, paging, format and effective client profile.
func (s *Server) homeKey(route string, r *http.Request, pr *Request) string {
	q := url.Values{}
	for k, vs := range r.URL.Query() {
		switch strings.ToLower(k) {
		case "x-plex-token", "x-plex-client-identifier", "x-plex-session-identifier", "x-plex-device-name":
			continue
		}
		// selectHomeHubs treats identifiers as a set. Preserve value order
		// for other options, including those read with Values.Get.
		if k == "identifier" {
			vs = append([]string(nil), vs...)
			sort.Strings(vs)
		}
		q[k] = vs
	}
	caps := s.clientCaps(pr)
	caps.ClientID, caps.DeviceName = "", ""
	capsJSON, _ := json.Marshal(caps)
	h := sha256.New()
	for _, part := range []string{route, strconv.FormatInt(pr.User.ID, 10), q.Encode(), strconv.Itoa(int(pr.Format)),
		strconv.Itoa(pr.Start), strconv.Itoa(pr.Size), strconv.FormatBool(pr.HasPage), strconv.FormatBool(pr.Remote),
		pr.Product, pr.Version, pr.Platform, pr.PlatformVersion, pr.Device, pr.Model,
		pr.Language, pr.ProfileExtra, pr.ClientCapabilities, string(capsJSON), strconv.FormatBool(pr.hideUnwatchedEpisodeCounts)} {
		h.Write([]byte(part))
		h.Write([]byte{0})
	}
	if pr.RowLocale != "" && pr.RowLocale != "en" {
		h.Write([]byte(pr.RowLocale))
	}
	return hex.EncodeToString(h.Sum(nil))
}

type recommendationRevisionSource interface {
	RecommendationRevision(viewerID int64) uint64
}

const sectionHomePrefix = "hubs/sections/"

func isSectionHome(route string) bool { return strings.HasPrefix(route, sectionHomePrefix) }

func (s *Server) sectionRecommendationRevision(route string, viewerID int64) uint64 {
	if !isSectionHome(route) {
		return 0
	}
	if source, ok := s.recommender().(recommendationRevisionSource); ok {
		return source.RecommendationRevision(viewerID)
	}
	return 0
}

type homeStamp struct {
	authorization    string
	recommendations  uint64
	sectionCatalogue uint64
	kindSync         uint64
}

func (s homeStamp) matches(other homeStamp, pluginItems bool) bool {
	return s.authorization == other.authorization && s.recommendations == other.recommendations && s.sectionCatalogue == other.sectionCatalogue && (!pluginItems || s.kindSync == other.kindSync)
}

// homeStamps returns the hard stamp (a mismatch rebuilds on the request)
// and the soft one (a mismatch refreshes behind the response).
func (s *Server) homeStamps(ctx context.Context, pr *Request, rev frontend.HomeRevision, route string) (homeStamp, string) {
	restricted := s.viewerRestricted(pr.User)
	userJSON, _ := json.Marshal(pr.User)
	var layout, config, catalog, libs, kindSync, availability, pins uint64
	if fn := s.getHost().PageFreshness; fn != nil {
		f := fn()
		layout, config, catalog, libs, kindSync, availability = f.Layout, f.Config, f.Catalog, f.Libraries, f.KindSync, f.Availability
		pins = f.PlaybackPins
	}
	section := isSectionHome(route)
	viewer := rev.Viewer
	var sectionHard string
	soft := strconv.FormatUint(catalog, 36)
	if section && rev.ScopedSectionHubs {
		scope := frontend.SectionHubScopeFrom(ctx)
		selected := []frontend.SectionHubRevision{rev.MovieHubs, rev.ShowHubs}
		switch scope.Media {
		case frontend.TypeMovie:
			selected = selected[:1]
		case frontend.TypeShow:
			selected = selected[1:]
		}
		restricted = restricted || rev.SectionUsesRules
		viewer, availability, soft = rev.SectionViewer, rev.SectionGateFallback, rev.Viewer
		sectionHard = fmt.Sprintf("|%q|%d|%d|%q", rev.SectionGatePolicy, pins, rev.SectionMembershipLoss, rev.SectionCollectionHash)
		soft += fmt.Sprintf("|%d", rev.SectionMembership)
		for _, revisions := range selected {
			sectionHard += fmt.Sprintf("|%d|%d", revisions.Visibility, revisions.Revocations)
			soft += fmt.Sprintf("|%d|%d", revisions.Generation, revisions.Admissions)
		}
	}
	hard := viewer + "|" + strconv.FormatUint(availability, 36) + "|" + strconv.FormatUint(layout, 36) + "|" + strconv.FormatUint(config, 36) + "|" + strconv.FormatUint(libs, 36) + "|" + strconv.FormatBool(restricted) + "|" + strconv.FormatBool(pr.User.Delegated) + "|" + string(userJSON) + sectionHard
	if restricted {
		hard += "|" + strconv.FormatInt(rev.Policy, 36)
	} else if !section || !rev.ScopedSectionHubs {
		soft += "|" + strconv.FormatInt(rev.Policy, 36)
	}
	if live, ok := s.svc().liveTV.(frontend.LiveHomeShelves); ok && s.liveTVEnabled() {
		soft += "|" + live.LiveHomeRevision(ctx, pr.User)
	}
	hc := s.hubContext(pr, 0)
	soft += "|" + hc.Daypart + "|" + strconv.FormatBool(hc.Weekend) + "|" + hc.Now.Format("2006-01-02T15")
	stamp := homeStamp{authorization: hard, kindSync: kindSync}
	if section {
		stamp.recommendations = s.sectionRecommendationRevision(route, pr.User.ID)
		if !rev.ScopedSectionHubs {
			stamp.sectionCatalogue = catalog
		}
	}
	return stamp, soft
}

func withSectionHubGateRevision(ctx context.Context, rev frontend.HomeRevision) context.Context {
	if !rev.ScopedSectionHubs {
		return ctx
	}
	scope := frontend.SectionHubScopeFrom(ctx)
	scope.GateRevision = fmt.Sprintf("%s/%d/%d/%d/%d/%d",
		rev.SectionGatePolicy, rev.SectionGateFallback, rev.MovieHubs.Admissions, rev.MovieHubs.Revocations,
		rev.ShowHubs.Admissions, rev.ShowHubs.Revocations)
	return frontend.WithSectionHubScope(ctx, scope)
}

// detachedTemplate keeps what a background rebuild needs from a request:
// its URL and headers, without its body or context.
func detachedTemplate(r *http.Request, pr *Request) (*http.Request, Request) {
	t := &http.Request{Method: http.MethodGet, URL: r.URL, Header: r.Header.Clone(), Host: r.Host, RemoteAddr: r.RemoteAddr, Proto: r.Proto, ProtoMajor: r.ProtoMajor, ProtoMinor: r.ProtoMinor}
	return t, *pr
}

func (s *Server) storeHome(ctx context.Context, e *homeEntry) {
	if e.outcome == homeFailed || (isSectionHome(e.route) && e.outcome == homeProvisional) || !responseexpiry.Valid(e.until, s.now()) || !e.checks.Valid(ctx) {
		return
	}
	e.size = int64(len(e.body)+len(e.gz)) + 2048
	for _, r := range e.impressions {
		e.size += int64(len(r.id)+len(r.title)) + 8*int64(len(r.keys)) + 64
	}
	c := s.homeCache()
	c.mu.Lock()
	defer c.mu.Unlock()
	if ctx.Err() != nil || e.size > homeCacheMaxBytes/8 {
		return
	}
	old := c.entries[e.key]
	if e.flight != nil {
		// A refresh may only publish while its entry still owns the flight.
		if old == nil || old.flight != e.flight {
			return
		}
		e.usedAt, e.tmpl, e.pr, e.smallHost = old.usedAt, old.tmpl, old.pr, old.smallHost
	}
	if old != nil {
		// A pending template can replace an older cache miss or a failed
		// refresh. Keep any compatible refresh that is already in progress.
		if e.pending && old.hard.matches(e.hard, old.pluginItems) &&
			(old.queued || old.flight != nil) {
			return
		}
		// Compare build starts so a slow build cannot undo a newer publication.
		if old.generation > e.generation || old.hard.recommendations > e.hard.recommendations {
			return
		}
		if e.outcome == homeProvisional && old.outcome < homeProvisional && old.hard.matches(e.hard, old.pluginItems) &&
			responseexpiry.Valid(old.until, s.now()) {
			if len(old.checks) == 0 {
				return
			}
			c.mu.Unlock()
			valid := old.checks.Valid(ctx)
			c.mu.Lock()
			if c.entries[e.key] != old || (e.flight != nil && old.flight != e.flight) || ctx.Err() != nil ||
				(valid && responseexpiry.Valid(old.until, s.now())) {
				return
			}
		}
		c.bytes -= old.size
		if e.flight != nil || old.hard.matches(e.hard, old.pluginItems) {
			e.queued, e.flight = old.queued, old.flight
		}
		delete(c.entries, e.key)
	}
	for len(c.entries) >= homeCacheMaxEntries || c.bytes+e.size > homeCacheMaxBytes {
		var victim *homeEntry
		for _, o := range c.entries {
			if victim == nil || o.usedAt.Before(victim.usedAt) {
				victim = o
			}
		}
		if victim == nil {
			break
		}
		c.bytes -= victim.size
		delete(c.entries, victim.key)
	}
	c.entries[e.key] = e
	c.bytes += e.size
}

// Only the refresh template is retained. A subsequent request must still
// check policy and either build its own partial or serve a complete screen.
func (s *Server) schedulePendingHome(ctx context.Context, pending homeEntry) {
	pending.pending = true
	pending.outcome = homeEmpty
	pending.builtAt = time.Now()
	pending.usedAt = pending.builtAt
	s.storeHome(ctx, &pending)
	s.queueHomeRefresh(pending.key, &pending)
}

func (s *Server) queueHomeRefresh(key string, expected *homeEntry) {
	c := s.homeCache()
	c.mu.Lock()
	e := c.entries[key]
	if e != expected || e.queued || e.flight != nil {
		c.mu.Unlock()
		return
	}
	e.queued = true
	c.mu.Unlock()
	select {
	case c.queue <- key:
	default:
		c.mu.Lock()
		if e := c.entries[key]; e == expected {
			e.queued = false
		}
		c.mu.Unlock()
	}
}

// homeRefresher handles soft refreshes prompted by a request.
func (s *Server) homeRefresher() {
	defer s.wg.Done()
	for {
		select {
		case <-s.ctx.Done():
			return
		case key := <-s.homeCache().queue:
			s.refreshHome(key)
		}
	}
}

func (s *Server) refreshHome(key string) {
	c := s.homeCache()
	c.mu.Lock()
	e := c.entries[key]
	if e == nil || e.flight != nil {
		c.mu.Unlock()
		return
	}
	e.queued = false
	// Claim the flight before reading revisions so a concurrent request
	// cannot schedule another rebuild while this one samples its inputs.
	flight := &homeFlight{hard: e.hard}
	e.flight = flight
	build, tmpl, prc := e.build, e.tmpl, e.pr
	c.generation++
	generation := c.generation
	route, recorded, recordedSoft, smallHost := e.route, e.hard, e.soft, e.smallHost
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		if cur := c.entries[key]; cur != nil && cur.flight == flight {
			cur.flight = nil
		}
		c.mu.Unlock()
	}()
	// Start from the server context so an exact rebuild has its own deadline
	// and can fill rows that exceeded the foreground budget.
	ctx, cancel := context.WithTimeout(s.ctx, homeRefreshTimeout)
	defer cancel()
	prc.wideCardOverlays = s.wideCardOverlaysAvailable()
	ctx = frontend.WithSectionHubScope(withRequest(ctx, &prc), e.scope)
	if s.plexMetaOn() {
		ctx = frontend.WithPlexSaferRating(ctx)
	}
	ctx = reqmemo.With(ctx)
	if smallHost {
		ctx = frontend.WithSmallHostHomeRead(ctx)
	}
	pr := FromContext(ctx)
	rev, ok, err := s.homeRevision(ctx, pr.User)
	if !ok || err != nil {
		return
	}
	hard, soft := s.homeStamps(ctx, pr, rev, route)
	if isSectionHome(route) && !recorded.matches(hard, e.pluginItems) {
		// This entry cannot be served under the new visibility rules.
		return
	}
	if !e.pending && isSectionHome(route) && recordedSoft == soft && time.Since(e.builtAt) < homeRefreshAfter {
		return
	}
	buildCtx, expiry, cacheable := s.getHost().TrackBrowseExpiry(withSectionHubGateRevision(ctx, rev))
	if !cacheable {
		return
	}
	r := tmpl.WithContext(buildCtx)
	b := s.buildHomeScreen(r, build)
	if b.err != nil || b.skipCache || b.outcome == homeFailed || pr.versionErr != nil || ctx.Err() != nil {
		return
	}
	entry, err := s.prepareHomeEntry(r, b, homeEntry{key: key, route: route, hard: hard, soft: soft,
		generation: generation, scope: e.scope, build: build, flight: flight, until: expiry.Until(), checks: expiry.Checks()})
	if err == nil {
		s.collectHomeEntryFacts(r, b, entry)
		s.storeHome(ctx, entry)
	}
}

// gzipBody precompresses a stored body the way writeBody would.
func gzipBody(body []byte) []byte {
	if len(body) <= 1024 {
		return nil
	}
	var buf bytes.Buffer
	_ = writeGzip(&buf, body)
	return buf.Bytes()
}

// homeImpression is one written row as recordImpressions reports it: the
// row's identity and its item keys (the recommender reads nothing else).
type homeImpression struct {
	id, title string
	keys      []frontend.RatingKey
}

// impressionHubs is what recordImpressions reports for the written rows.
func (s *Server) impressionHubs(ctx context.Context, pr *Request, written []model.Hub, served map[string]frontend.Hub) []homeImpression {
	if _, ok := s.recommender().(frontend.ImpressionSink); !ok || pr.User == nil {
		return nil
	}
	hubs := make([]frontend.Hub, 0, len(written))
	byKey := make(map[frontend.RatingKey]frontend.Title)
	conflicts := make(map[frontend.RatingKey]bool)
	var candidates, projections []frontend.Title
	for _, mh := range written {
		h, ok := served[mh.HubIdentifier]
		if !ok {
			continue
		}
		hubs = append(hubs, h)
		for _, title := range h.Items {
			if previous, seen := byKey[title.Key]; seen {
				if !reflect.DeepEqual(previous, title) {
					conflicts[title.Key] = true
					projections = append(projections, title)
				}
				continue
			}
			byKey[title.Key] = title
			candidates = append(candidates, title)
		}
	}
	if len(projections) > 0 {
		ctx = s.prepareHomeVisibility(ctx, pr, append(projections, candidates...))
	}
	allowed := make(map[frontend.RatingKey]bool, len(candidates))
	for _, title := range s.filterAllowed(ctx, pr.User, candidates) {
		allowed[title.Key] = true
	}
	out := make([]homeImpression, 0, len(hubs))
	for _, h := range hubs {
		items := h.Items
		keys := make([]frontend.RatingKey, 0, len(items))
		if slices.ContainsFunc(items, func(title frontend.Title) bool { return conflicts[title.Key] }) {
			// Different projections of a title can have different policy facts.
			for _, title := range s.filterAllowed(ctx, pr.User, items) {
				keys = append(keys, title.Key)
			}
		} else {
			for _, title := range items {
				if allowed[title.Key] {
					keys = append(keys, title.Key)
				}
			}
		}
		out = append(out, homeImpression{id: h.ID, title: h.Title, keys: keys})
	}
	return out
}

func (s *Server) recordCompactImpressions(pr *Request, hc frontend.HubContext, rows []homeImpression) {
	sink, ok := s.recommender().(frontend.ImpressionSink)
	if !ok || pr.User == nil || len(rows) == 0 {
		return
	}
	hubs := make([]frontend.Hub, len(rows))
	for i, r := range rows {
		items := make([]frontend.Title, len(r.keys))
		for j, k := range r.keys {
			items[j].Key = k
		}
		hubs[i] = frontend.Hub{ID: r.id, Title: r.title, Items: items}
	}
	sink.RecordImpressions(pr.User, hc, hubs)
}

func (s *Server) warmKey(ctx context.Context, pr *Request, key frontend.RatingKey) {
	if key == 0 || pr == nil || pr.User == nil || libraryToolClient(pr) {
		return
	}
	if pw, ok := s.playback().(frontend.Prewarmer); ok {
		pw.Prewarm(frontend.DetachQueryStats(context.WithoutCancel(ctx)), pr.User, key, s.clientCaps(pr), frontend.PrewarmOptions{Reason: frontend.PrewarmBrowse})
	}
}

// BackgroundBusy is how many Home screens are queued for or being rebuilt
// behind a response: the performance gate waits for none before each
// measured request.
func (s *Server) BackgroundBusy() int {
	if s.homeCache() == nil {
		return 0
	}
	c := s.homeCache()
	c.mu.Lock()
	defer c.mu.Unlock()
	n := len(c.queue)
	for _, e := range c.entries {
		if e.queued || e.flight != nil {
			n++
		}
	}
	return n
}
