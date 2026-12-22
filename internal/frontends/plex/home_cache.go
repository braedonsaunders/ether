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
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/activity"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
	"github.com/braedonsaunders/ether/internal/perftrace"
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
	// A pending screen can be reused until its inputs settle or this limit.
	homePartialTTL = 15 * time.Second
	// homeMaxStale: rebuild on the request if a refresh is not already running.
	homeMaxStale = 30 * time.Minute
	// homeRefreshQueue bounds pending background rebuilds; one runs at a time.
	homeRefreshQueue = 64
)

type homeOutcome uint8

// Outcomes are ordered so a section failure takes precedence.
const (
	homeComplete homeOutcome = iota
	homeEmpty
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
	// partial is set when an input was still pending (frontend.ReportHomeWorkPending).
	// The screen is stored and served until that work finishes.
	partial bool

	posterRatings *posterRatingPage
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
	partial     bool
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
	queued      bool
	flight      *homeFlight
	retryAt     time.Time
	retryEpoch  uint64
}

type homeFlight struct {
	hard homeStamp
}

type homeCache struct {
	mu             sync.Mutex
	entries        map[string]*homeEntry
	cold           map[string]*coldHomeBuild
	closing        bool
	activity       activity.Tracker
	bytes          int64
	generation     uint64
	queue          chan string
	refreshRunning bool
}

func newHomeCache() *homeCache {
	return &homeCache{
		entries: make(map[string]*homeEntry),
		queue:   make(chan string, homeRefreshQueue),
	}
}

// serveHome answers a Home route from the viewer's cached screen, or builds,
// writes and stores it.
func (s *Server) serveHome(w http.ResponseWriter, r *http.Request, route string, build homeBuildFunc) {
	ctx := r.Context()
	timed := r.Method == http.MethodGet && frontend.HasHomeResponseBudget(ctx)
	if timed {
		deadline, _ := frontend.HomeResponseDeadline(ctx)
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
		r = r.WithContext(ctx)
	}
	manage, _ := r.Context().Value(manageSectionHubsKey{}).(bool)
	if r.Method == http.MethodGet && !manage {
		s.refreshLiveFavorites(r)
	}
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
	if s.homeCache() == nil || pr == nil || pr.User == nil {
		uncached()
		return
	}
	section := isSectionHome(route)
	if section {
		traceSectionHubPhase(ctx, "section_hubs_revision")
	}
	rev, ok, err := s.homeRevision(ctx, pr.User)
	if err != nil {
		if section {
			perftrace.CataloguePhase(ctx, "section_hubs_revision_failed")
		}
		if timed && ctx.Err() != nil {
			writePluginShelfError(w, ctx.Err())
		} else {
			s.writeErr(w, r, err)
		}
		return
	}
	if !ok {
		uncached()
		return
	}
	if section {
		traceSectionHubPhase(ctx, "section_hubs_cache_validation")
	}
	key := s.homeKey(route, r, pr)
	hard, soft := s.homeResponseStamps(ctx, pr, rev, route)
	c := s.homeCache()
	now := time.Now()
	c.mu.Lock()
	e := c.entries[key]
	valid, recommendationStale := false, false
	if e != nil && responseexpiry.Valid(e.until, s.now()) && e.hard.matchesExceptRecommendations(hard, e.pluginItems) {
		recommendationStale = e.hard.recommendations != hard.recommendations
		// A recommendation publication changes which authorized titles we
		// suggest. Keep the complete screen while its replacement is read.
		valid = !recommendationStale || timed && !section && e.outcome == homeComplete && !e.partial
	}
	if valid && len(e.checks) != 0 {
		c.mu.Unlock()
		valid = e.checks.Valid(ctx)
		c.mu.Lock()
		valid = valid && c.entries[key] == e && responseexpiry.Valid(e.until, s.now())
	}
	if valid {
		age := now.Sub(e.builtAt)
		refreshing := e.flight != nil && e.flight.hard == hard
		sectionChanged := section && rev.ScopedSectionHubs && e.soft != soft
		if smallHost || age < homeMaxStale || refreshing || sectionChanged {
			e.usedAt = now
			if !head {
				e.tmpl, e.pr = detachedTemplate(r, pr)
				e.smallHost = smallHost
			}
			stale := recommendationStale || e.soft != soft || age >= homeRefreshAfter
			body, gz, offset, total, partial := e.body, e.gz, e.offset, e.total, e.partial
			impressions, warm, section := e.impressions, e.warm, e.section
			c.mu.Unlock()
			perftrace.CacheHit(ctx)
			if partial {
				writeHomePartialHeaders(w)
			}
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
	if timed {
		flight := s.startColdHomeLocked(r, build, key, route, rev, hard, soft, smallHost)
		c.mu.Unlock()
		s.waitColdHome(w, r, flight)
		return
	}
	c.generation++
	generation := c.generation
	c.mu.Unlock()
	e, b, stored, err := s.buildHomeEntry(r, build, key, route, rev, hard, soft, smallHost, generation)
	if err != nil {
		writeBuiltHomeError(w, b, err)
		return
	}
	s.deliverBuiltHome(w, r, e, b, stored)
}

func writeBuiltHomeError(w http.ResponseWriter, b homeBuild, err error) {
	if b.err == nil {
		writeHTTPError(w, http.StatusInternalServerError)
		return
	}
	writePluginShelfError(w, err)
}

func (s *Server) buildHomeEntry(r *http.Request, build homeBuildFunc, key, route string, rev frontend.HomeRevision, hard homeStamp, soft string, smallHost bool, generation uint64) (*homeEntry, homeBuild, bool, error) {
	ctx := r.Context()
	pr := FromContext(ctx)
	buildCtx, expiry, cacheable := s.getHost().TrackBrowseExpiry(withSectionHubGateRevision(ctx, rev))
	r = r.WithContext(buildCtx)
	b := s.buildHomeScreen(r, build)
	if b.err != nil {
		return nil, b, false, b.err
	}
	tmpl, prc := detachedTemplate(r, pr)
	entry := homeEntry{key: key, route: route, hard: hard, soft: soft,
		generation: generation, smallHost: smallHost, scope: frontend.SectionHubScopeFrom(ctx), build: build, tmpl: tmpl, pr: prc, pluginItems: b.pluginItems}
	entry.until, entry.checks = expiry.Until(), expiry.Checks()
	e, err := s.prepareHomeEntry(r, b, entry)
	if err != nil {
		s.log.Error("encode response", "path", r.URL.Path, "err", err)
		return nil, b, false, err
	}
	publishHomePartial(r, e.body)
	s.collectHomeEntryFacts(r, b, e)
	stored := pr.versionErr == nil
	if !b.skipCache && cacheable && stored {
		stored = s.storeHome(buildCtx, e)
	}
	return e, b, stored, nil
}

func (s *Server) deliverBuiltHome(w http.ResponseWriter, r *http.Request, e *homeEntry, b homeBuild, stored bool) bool {
	if b.skipCache || b.partial || b.outcome == homeFailed {
		writeHomePartialHeaders(w)
	}
	written := s.writeBody(w, r, http.StatusOK, e.body, e.gz, e.offset, e.total)
	if written && stored {
		b.submitPosterRatings()
	}
	ctx := r.Context()
	pr := FromContext(ctx)
	s.recordCompactImpressions(pr, s.hubContext(pr, e.section), e.impressions)
	s.warmKey(ctx, pr, e.warm)
	return written
}

// writeHomePartialHeaders tells the client not to keep a screen that lacks
// rows still being prepared.
func writeHomePartialHeaders(w http.ResponseWriter) {
	w.Header().Set("X-Ether-Home-Partial", "1")
	w.Header().Set("Cache-Control", "no-store")
}

// prepareHomeEntry encodes and stamps a screen for either publication path.
func (s *Server) prepareHomeEntry(r *http.Request, b homeBuild, e homeEntry) (*homeEntry, error) {
	body, err := s.encodeResponse(r, b.mc)
	if err != nil {
		return nil, err
	}
	s.saveHomeCheckpoint(r.Context(), b.mc, body)
	e.body, e.gz = body, gzipBody(body)
	e.offset, e.total = b.mc.Offset, b.mc.TotalSize
	e.builtAt = time.Now()
	e.usedAt = e.builtAt
	e.outcome, e.pluginItems, e.section, e.partial = b.outcome, b.pluginItems, b.section, b.partial
	if e.outcome == homeComplete && len(b.mc.Hub) == 0 {
		e.outcome = homeEmpty
	}
	return &e, nil
}

func (s *Server) collectHomeEntryFacts(r *http.Request, b homeBuild, e *homeEntry) {
	e.impressions = s.impressionHubs(FromContext(r.Context()), b.mc.Hub, b.served)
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
	library := frontend.SectionHubScopeFrom(ctx).Library
	omitAvailability := frontend.OmitHomeAvailabilityRevision(ctx)

	type snapshot struct {
		revision  frontend.HomeRevision
		supported bool
	}
	value, err := reqmemo.Do(ctx, fmt.Sprintf("plex:home-revision:%p:%d:%d:%t", s, viewer.ID, library, omitAvailability), func() (snapshot, error) {
		revision, supported, err := s.exp().HomeRevision(ctx, viewer)
		return snapshot{revision, supported}, err
	})
	return value.revision, value.supported, err
}

type homePluginReadKey struct{}

func buildingHomeScreen(ctx context.Context) bool {
	_, ok := ctx.Value(homePluginReadKey{}).(*atomic.Bool)
	return ok
}

type homeRefreshKey struct{}

// clientHomeBuild reports a Home screen built while a client waits. A
// background refresh keeps serving the stored screen, so it can wait for
// slow inputs instead of storing a partial one over it.
func clientHomeBuild(ctx context.Context) bool {
	return buildingHomeScreen(ctx) && ctx.Value(homeRefreshKey{}) == nil
}

// A plugin sync invalidates screens whose contents came from plugin items.
func markHomePluginRead(ctx context.Context) {
	if read, ok := ctx.Value(homePluginReadKey{}).(*atomic.Bool); ok {
		read.Store(true)
	}
}

func (s *Server) buildHomeScreen(r *http.Request, build homeBuildFunc) homeBuild {
	var read, pending atomic.Bool
	ctx := frontend.WithPublishedCollectionReads(frontend.WithPublishedAvailability(s.exp().NoProviderWait(r.Context())))
	ctx = frontend.WithHomeSourceReporter(ctx, s.getHost().ReportHomeSourceFailure)
	ctx = context.WithValue(ctx, homePluginReadKey{}, &read)
	ctx = frontend.WithFullHomeWorkPending(reqmemo.WithPageSnapshot(ctx), func() { pending.Store(true) })
	ctx, posterRatings := s.withPosterRatingPage(ctx)
	b := build(ctx, r.WithContext(ctx))
	if pending.Load() {
		// Stored like any screen, under a check that holds until pending
		// work finishes (responseexpiry, core.HomeWorkSettled). Rebuilding
		// before then would read the same unfinished inputs again.
		b.partial = true
		responseexpiry.From(ctx).MarkPartial()
		responseexpiry.Note(ctx, s.now().Add(homePartialTTL))
	}
	b.pluginItems = read.Load()
	if b.err != nil {
		return b
	}
	b.posterRatings = posterRatings
	for _, h := range b.mc.Hub {
		for _, item := range h.Metadata {
			if key, err := frontend.ParseRatingKey(item.RatingKey); err == nil && key.IsPluginKey() {
				b.pluginItems = true
			}
		}
	}
	return b
}

func (b homeBuild) submitPosterRatings() {
	if b.posterRatings == nil || len(b.posterRatings.candidates) == 0 {
		return
	}
	for _, h := range b.mc.Hub {
		b.posterRatings.submit(h.Metadata)
	}
}

// writeHomeBuild writes an uncached build exactly as the handler always did.
func (s *Server) writeHomeBuild(w http.ResponseWriter, r *http.Request, b homeBuild) {
	if b.err != nil {
		writePluginShelfError(w, b.err)
		return
	}
	if b.skipCache || b.partial || b.outcome == homeFailed {
		writeHomePartialHeaders(w)
	}
	pr := FromContext(r.Context())
	if s.writeStatus(w, r, http.StatusOK, b.mc) {
		b.submitPosterRatings()
	}
	if pr.versionErr == nil {
		s.recordCompactImpressions(pr, s.hubContext(pr, b.section), s.impressionHubs(pr, b.mc.Hub, b.served))
	}
	s.warmBrowseLink(r.Context(), pr, b.mc.Hub)
}

// homePlaybackMedia stamps only the session facts that can affect row media
// rendering. Timeline position is independent of the advertised media.
func (s *Server) homePlaybackMedia(pr *Request) string {
	if s.playback() == nil || pr.ClientID == "" {
		return ""
	}
	var media []string
	for _, ps := range s.playback().Sessions() {
		if ps != nil && ps.UserID == pr.User.ID && ps.ClientID == pr.ClientID {
			var release, version string
			if ps.Resolution != nil {
				release, version = ps.Resolution.Release.ID, ps.Resolution.VersionSelector
			}
			wire, _ := json.Marshal([]any{ps.ID, ps.Key, release, version, ps.Info})
			digest := sha256.Sum256(wire)
			media = append(media, hex.EncodeToString(digest[:]))
		}
	}
	slices.Sort(media)
	return strings.Join(media, ",")
}

// homeKey includes the request scope used by shelf generation links,
// along with the route, query, paging, format and effective client profile.
func (s *Server) homeKey(route string, r *http.Request, pr *Request) string {
	q := url.Values{}
	for k, vs := range r.URL.Query() {
		switch strings.ToLower(k) {
		case "x-plex-token", "x-plex-client-identifier", "x-plex-session-identifier", "x-plex-device-name",
			"x-plex-device-screen-resolution", "x-plex-device-pixel-ratio", "devicepixelratio":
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

func (s *Server) homeRecommendationRevision(viewerID int64) uint64 {
	if revision := s.getHost().RecommendationRevision; revision != nil {
		return revision(viewerID)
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
	return s.recommendations == other.recommendations && s.matchesExceptRecommendations(other, pluginItems)
}

func (s homeStamp) matchesExceptRecommendations(other homeStamp, pluginItems bool) bool {
	return s.authorization == other.authorization && s.sectionCatalogue == other.sectionCatalogue && (!pluginItems || s.kindSync == other.kindSync)
}

// homeStamps returns the hard stamp (a mismatch rebuilds on the request)
// and the soft one (a mismatch refreshes behind the response).
func (s *Server) homeStamps(ctx context.Context, pr *Request, rev frontend.HomeRevision, route string) (homeStamp, string) {
	restricted := s.viewerRestricted(pr.User)
	userJSON, _ := json.Marshal(pr.User)
	var layout, config, catalog, libs, kindSync, availability, pins, grants, accounts, safety, episodeOrder uint64
	if fn := s.getHost().PageFreshness; fn != nil {
		f := fn()
		layout, config, catalog, libs, kindSync, availability = f.Layout, f.Config, f.Catalog, f.Libraries, f.KindSync, f.Availability
		pins, grants, accounts, safety = f.PlaybackPins, f.Grants, f.Accounts, f.Safety
		episodeOrder = f.EpisodeOrder
	}
	section := isSectionHome(route)
	viewer := rev.MembershipStamp()
	var gateHard string
	soft := strconv.FormatUint(catalog, 36)
	if rev.ScopedSectionHubs {
		scope := frontend.SectionHubScopeFrom(ctx)
		selected := []frontend.SectionHubRevision{rev.MovieHubs, rev.ShowHubs}
		gateHard = fmt.Sprintf("|%q|%d", rev.SectionGatePolicy, rev.SectionGateFallback)
		if section {
			switch scope.Media {
			case frontend.TypeMovie:
				selected = selected[:1]
			case frontend.TypeShow:
				selected = selected[1:]
			}
			restricted = restricted || rev.SectionUsesRules
			if rev.SectionViewer != "" {
				viewer = rev.SectionViewer
			}
			availability = rev.SectionGateFallback
			gateHard += fmt.Sprintf("|%d|%d|%q", pins, rev.SectionMembershipLoss, rev.SectionCollectionHash)
			soft = strconv.FormatInt(rev.SectionMembership, 10)
		}
		for _, revisions := range selected {
			gateHard += fmt.Sprintf("|%d|%d", revisions.Visibility, revisions.Revocations)
			soft += fmt.Sprintf("|%d|%d", revisions.Generation, revisions.Admissions)
		}
	}
	hard := viewer + "|" + strconv.FormatUint(availability, 36) + "|" + strconv.FormatUint(layout, 36) + "|" + strconv.FormatUint(config, 36) + "|" + strconv.FormatUint(libs, 36) + "|" + strconv.FormatBool(restricted) + "|" + strconv.FormatBool(pr.User.Delegated) + "|" + string(userJSON) + gateHard
	hard += fmt.Sprintf("|%d|%d|%d|%d", grants, accounts, safety, episodeOrder)
	if !section {
		// Changes to the evidence behind Newly Available rows need a new
		// response even when ordinary activity can refresh behind the screen.
		hard += "|" + rev.AvailabilityRows + "|" + rev.Ranking
	}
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
	recommendations := rev.Recommendations
	if recommendations == 0 {
		recommendations = s.homeRecommendationRevision(pr.User.ID)
	}
	stamp := homeStamp{authorization: hard, kindSync: kindSync, recommendations: recommendations}
	if section && !rev.ScopedSectionHubs {
		stamp.sectionCatalogue = catalog
	}
	return stamp, soft
}

func (s *Server) homeResponseStamps(ctx context.Context, pr *Request, rev frontend.HomeRevision, route string) (homeStamp, string) {
	hard, soft := s.homeStamps(ctx, pr, rev, route)
	hard.authorization += "|" + s.homePlaybackMedia(pr)
	return hard, soft
}

func withSectionHubGateRevision(ctx context.Context, rev frontend.HomeRevision) context.Context {
	if !rev.ScopedSectionHubs {
		return ctx
	}
	scope := frontend.SectionHubScopeFrom(ctx)
	scope.SharedGate = rev.SharedSectionGate
	movies, shows := rev.MovieHubs, rev.ShowHubs
	if scope.SharedGate {
		switch scope.Media {
		case frontend.TypeMovie:
			shows = frontend.SectionHubRevision{}
		case frontend.TypeShow:
			movies = frontend.SectionHubRevision{}
		}
	}
	scope.GateRevision = fmt.Sprintf("%s/%d/%d/%d/%d/%d",
		rev.SectionGatePolicy, rev.SectionGateFallback, movies.Admissions, movies.Revocations,
		shows.Admissions, shows.Revocations)
	return frontend.WithSectionHubScope(ctx, scope)
}

// detachedTemplate keeps what a background rebuild needs from a request:
// its URL and headers, without its body or context.
func detachedTemplate(r *http.Request, pr *Request) (*http.Request, Request) {
	t := &http.Request{Method: http.MethodGet, URL: r.URL, Header: r.Header.Clone(), Host: r.Host, RemoteAddr: r.RemoteAddr, Proto: r.Proto, ProtoMajor: r.ProtoMajor, ProtoMinor: r.ProtoMinor}
	return t, *pr
}

func (s *Server) storeHome(ctx context.Context, e *homeEntry) bool {
	if e.outcome == homeFailed || e.partial && e.outcome == homeEmpty ||
		!responseexpiry.Valid(e.until, s.now()) || !e.checks.Valid(ctx) {
		return false
	}
	e.size = int64(len(e.body)+len(e.gz)) + 2048
	for _, r := range e.impressions {
		e.size += int64(len(r.id)+len(r.title)) + 8*int64(len(r.keys)) + 64
	}
	c := s.homeCache()
	c.mu.Lock()
	defer c.mu.Unlock()
	if ctx.Err() != nil || e.size > homeCacheMaxBytes/8 {
		return false
	}
	old := c.entries[e.key]
	if e.flight != nil {
		// A refresh may only publish while its entry still owns the flight.
		if old == nil || old.flight != e.flight {
			return false
		}
		e.usedAt, e.tmpl, e.pr, e.smallHost = old.usedAt, old.tmpl, old.pr, old.smallHost
	}
	if old != nil {
		// Compare build starts so a slow build cannot undo a newer publication.
		if old.generation > e.generation || old.hard.recommendations > e.hard.recommendations {
			return false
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
			// Retain the entry owning the flight even under cache pressure.
			break
		}
		c.bytes -= victim.size
		delete(c.entries, victim.key)
	}
	c.entries[e.key] = e
	c.bytes += e.size
	return true
}

func (s *Server) queueHomeRefresh(key string, expected *homeEntry) {
	c := s.homeCache()
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entries[key]
	if c.closing || e == nil || e != expected || e.queued || e.flight != nil || len(c.queue) == cap(c.queue) {
		return
	}
	if s.now().Before(e.retryAt) && e.retryEpoch == frontend.HomeWorkEpoch() {
		return
	}
	e.queued = true
	c.activity.Add()
	c.queue <- key
	if !c.refreshRunning {
		c.refreshRunning = true
		s.wg.Add(1)
		go s.homeRefresher(c)
	}
}

func (s *Server) homeRefresher(c *homeCache) {
	defer s.wg.Done()
	for {
		c.mu.Lock()
		if len(c.queue) == 0 {
			c.refreshRunning = false
			c.mu.Unlock()
			return
		}
		key := <-c.queue
		closing := c.closing
		c.mu.Unlock()
		if !closing {
			s.refreshHome(key)
		}
		c.activity.Done()
	}
}

func (s *Server) refreshHome(key string) {
	c := s.homeCache()
	c.mu.Lock()
	e := c.entries[key]
	if c.closing || e == nil || e.flight != nil {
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
	ctx, cancel := context.WithCancel(context.WithValue(s.ctx, homeRefreshKey{}, true))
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
	hard, soft := s.homeResponseStamps(ctx, pr, rev, route)
	if isSectionHome(route) && !recorded.matches(hard, e.pluginItems) {
		// This entry cannot be served under the new visibility rules.
		return
	}
	if isSectionHome(route) && recordedSoft == soft && time.Since(e.builtAt) < homeRefreshAfter {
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
	if b.partial && e.outcome == homeComplete && !e.partial &&
		recorded.matchesExceptRecommendations(hard, e.pluginItems) && responseexpiry.Valid(e.until, s.now()) && e.checks.Valid(ctx) {
		c.mu.Lock()
		if c.entries[key] == e && e.flight == flight {
			e.retryAt = expiry.Until()
			e.retryEpoch = frontend.HomeWorkEpochFor(buildCtx)
		}
		c.mu.Unlock()
		return
	}
	entry, err := s.prepareHomeEntry(r, b, homeEntry{key: key, route: route, hard: hard, soft: soft,
		generation: generation, scope: e.scope, build: build, flight: flight, until: expiry.Until(), checks: expiry.Checks()})
	if err == nil {
		s.collectHomeEntryFacts(r, b, entry)
		if s.storeHome(ctx, entry) {
			b.submitPosterRatings()
		}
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

// homeImpression is one written row reported to the recommender: the
// row's identity and its item keys (the recommender reads nothing else).
type homeImpression struct {
	id, title string
	keys      []frontend.RatingKey
}

// impressionHubs uses the rendered membership. The paint already applied
// visibility and paging, so recording needs neither policy nor catalogue reads.
func (s *Server) impressionHubs(pr *Request, written []model.Hub, served map[string]frontend.Hub) []homeImpression {
	if _, ok := s.recommender().(frontend.ImpressionSink); !ok || pr.User == nil {
		return nil
	}
	out := make([]homeImpression, 0, len(written))
	for _, rendered := range written {
		hub, ok := served[rendered.HubIdentifier]
		if !ok {
			continue
		}
		keys := make([]frontend.RatingKey, 0, len(rendered.Metadata))
		for _, item := range rendered.Metadata {
			if key, err := frontend.ParseRatingKey(item.RatingKey); err == nil {
				keys = append(keys, key)
			}
		}
		out = append(out, homeImpression{id: hub.ID, title: hub.Title, keys: keys})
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
	if home, ok := sink.(frontend.HomeImpressionSink); ok {
		home.RecordHomeImpressions(pr.User, hc, hubs)
		return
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

// BackgroundBusy counts Home screens and guide work that are queued or
// still being built behind a response.
func (s *Server) BackgroundBusy() int {
	n := 0
	s.liveGuideDay.mu.Lock()
	if s.liveGuideDay.building {
		n++
	}
	s.liveGuideDay.mu.Unlock()
	c := s.homeCache()
	if c == nil {
		return n
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	n += len(c.queue)
	for _, e := range c.entries {
		if e.queued || e.flight != nil {
			n++
		}
	}
	return n
}

func (s *Server) backgroundSignals() []<-chan struct{} {
	var guide <-chan struct{}
	s.liveGuideDay.mu.Lock()
	if s.liveGuideDay.building {
		guide = s.liveGuideDay.ready
	}
	s.liveGuideDay.mu.Unlock()
	// A detached shelf may publish rows and queue another Home build.
	shelf := s.pluginShelfWork.Idle()
	if c := s.homeCache(); c != nil {
		return []<-chan struct{}{guide, shelf, c.activity.Idle()}
	}
	return []<-chan struct{}{guide, shelf}
}
