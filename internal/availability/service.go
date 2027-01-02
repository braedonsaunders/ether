// Package availability discovers releases incrementally and spends a bounded
// background allowance validating useful candidates. Recent releases require
// sticky, profile-aware evidence for discovery; older catalogue entries need no
// background search.
package availability

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/lifecycle"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
	"github.com/braedonsaunders/ether/internal/schedule"
	"github.com/braedonsaunders/ether/internal/store"
)

type Feeds interface {
	FeedSources() []core.ReleaseFeed
	Recent(context.Context, string, int, int) ([]core.Release, error)
}
type Catalog interface {
	ReleaseMatches(context.Context, []core.Release) ([][]core.Title, error)
	CachedTitle(context.Context, core.RatingKey) (*core.Title, error)
	CachedTitles(context.Context, []core.RatingKey) ([]core.Title, error)
}
type Validator interface {
	FeedCandidate(context.Context, *core.Title, core.Release) (core.Release, string, error)
	VerifyFeedCandidate(context.Context, *core.Title, core.Release) error
}
type FeedUpgradeState uint8

const (
	FeedUpgradeComplete FeedUpgradeState = iota
	FeedUpgradePolicyPending
	FeedUpgradeWaitingForPeers
	FeedUpgradeWaitingForFirstResultPeers
)

func (s FeedUpgradeState) WaitingForPeers() bool {
	return s == FeedUpgradeWaitingForPeers || s == FeedUpgradeWaitingForFirstResultPeers
}

type Deps struct {
	// Settled, when set, is closed once the first pages after a start are built.
	Settled          <-chan struct{}
	FeedUpgradeState func() FeedUpgradeState
	DB               *sql.DB
	Config           func() config.Config
	Feeds            Feeds
	// SavedFeeds are the sources as saved, or an error if one can't be read. Nil: Feeds.
	SavedFeeds      func(context.Context) ([]core.ReleaseFeed, error)
	Catalog         Catalog
	Validator       Validator
	Seal            func(string) (string, error)
	Open            func(string) (string, error)
	CacheCheck      func(context.Context, []string) (map[string]bool, bool)
	CacheCheckFiles func(context.Context, []string) (map[string]bool, map[string][][]debrid.File, bool)
	// CachedRelease reports a provider-confirmed cached file without a request.
	CachedRelease func(core.Release) bool
	PackFiles     func(context.Context, core.Release) (func(*core.ReleaseTarget) bool, bool)
	// OpenFolders lists the libraries of own folders that every viewer may see.
	OpenFolders func(context.Context) ([]core.LibraryID, error)
	// PendingPlays lists the titles that a viewer has played and whose last position isn't
	// stored yet.
	PendingPlays func(userID int64) []core.RatingKey
	// Search reads cached releases for season detail evidence.
	Search           func(context.Context, core.SearchRequest) ([]core.Release, error)
	Active           func() bool
	VerifyContext    func(context.Context) (context.Context, func())
	Now              func() time.Time
	Logger           *slog.Logger
	ConfigGeneration func() uint64
	// ReportDiscoveryDemand forwards coalesced viewer demand to the leader.
	ReportDiscoveryDemand func(context.Context)
	// ReportSeasonRevisit tells the leader that a followed season's next
	// look was scheduled on this node (WakeSeasonRevisits there).
	ReportSeasonRevisit func(context.Context)
	// FeedsBrought is told once in a cycle in which feeds listed new rows.
	FeedsBrought func(context.Context)
	// Pace is the least time between two background requests to one
	// indexer (zero: no spacing), keeping feed and verification traffic paced.
	Pace time.Duration
	// Async enables resumable admission of retained evidence for a new gate policy.
	Async     bool
	Clustered bool
	// EpisodesPlayable receives the episodes a gate change made playable.
	// It is called synchronously after the gate commit and must not block.
	EpisodesPlayable func([]core.RatingKey)
}

type Service struct {
	episodeGateCutoff    atomic.Int64 // Unix time
	noFeedSince          *time.Time   // zero with a feed; guarded by runMu
	verdictMu            sync.Mutex
	verdictQueue         verdictQueue // guarded by verdictMu
	verdictCtx           context.Context
	verdictStop          context.CancelFunc
	visibilityMu         sync.Mutex
	visibilityRevision   uint64
	discoveryPending     map[core.RatingKey]core.Title // guarded by visibilityMu
	discoveryPublishing  bool                          // guarded by visibilityMu
	bgCtx                context.Context
	bgStop               context.CancelFunc
	bg                   sync.WaitGroup
	closed               bool // guarded by visibilityMu
	db                   *sql.DB
	cfg                  func() config.Config
	d                    Deps
	now                  func() time.Time
	log                  *slog.Logger
	runMu                sync.Mutex
	feedRests            map[string]time.Time // until when a feed's gap isn't asked for; guarded by runMu
	feedRepeats          map[string]int       // how often in a row a feed has sent the same page for an older one; guarded by runMu
	pagesUsedUp          map[string]string    // day on which a feed's requests were used up; guarded by runMu
	wake                 chan struct{}
	cacheSeeded          bool
	rowLimit             int // retainedRows, smaller in tests
	discoveryDemand      atomic.Bool
	discoveryReport      atomic.Int64
	hasGateTable         bool
	hasCatalogTitles     bool
	hasSeasonRevealTable bool
	revealMu             sync.Mutex
	revealInFlight       map[core.RatingKey]bool
	revealChecked        map[core.RatingKey]time.Time
	revealRuns           []time.Time
	revisitWake          chan struct{}
	revisitReady         atomic.Bool
	revisitWritten       map[core.RatingKey]revisitWrite // guarded by revealMu
	gateRev              atomic.Uint64
	gateSeedWork         lifecycle.Activity
	seasonRevealWork     lifecycle.Activity
	gateSeeds            map[string]gateSeedState // guarded by visibilityMu
	lastVerifyPolicy     string
	carryReview          gateCarryReview // guarded by runMu
	startedAt            time.Time       // of the first cycle; guarded by runMu
	filmsRejudged        bool            // guarded by runMu
	episodesRejudged     bool
	marksSettled         bool // guarded by runMu
	hasLocalFiles        bool
	dueEpisodesSince     atomic.Int64 // Unix time
	shownDatesMu         sync.Mutex
	shownDatesRead       atomic.Pointer[shownDatesRead]
	storedShownDates     func(context.Context) (cutoff, since int64, err error)
	dueCopies            atomic.Uint64 // copies found by searches for due episodes
	dueMu                sync.Mutex
	due                  dueSearches                  // guarded by dueMu
	openedSearches       map[core.RatingKey]time.Time // guarded by revealMu
	hasWatchState        bool
	begunMu              sync.Mutex
	begun                map[int64]begunEpisodes // by viewer; guarded by begunMu
	ownFilesNew          atomic.Bool
	ownFilesDue          time.Time                    // guarded by runMu
	ownUndatedNew        bool                         // guarded by runMu
	ownUndatedDue        time.Time                    // guarded by runMu
	feedAgain            feedRereading                // guarded by runMu
	refusalsAsked        bool                         // guarded by runMu
	filmsInReview        bool                         // guarded by runMu
	reviewPolicy         string                       // of filmsReviewed; guarded by runMu
	stampsCarried        bool                         // guarded by runMu
	restedBy             string                       // guarded by runMu, the settings copies rest by
	stampsWait           time.Time                    // how long checks wait for a source; guarded by runMu
	lastReviewPolicy     string                       // by which every film has been judged; guarded by runMu
	datesLate            int                          // answers of TMDB waited for in vain in this cycle; guarded by runMu
	filmsReviewed        map[core.RatingKey]time.Time // when a film may be judged again; guarded by runMu
	filmReviewFor        time.Duration
	began                int64                  // when a version with these rules first ran here, 0 = unknown
	marks                markReview             // guarded by runMu
	titleChecks          map[core.RatingKey]int // copies checked outside the allowance in this cycle; guarded by runMu
	snapMu               sync.RWMutex
	snap                 discoverySnap
	paceMu               sync.Mutex
	paced                map[string]time.Time // indexer -> next free slot (wall clock)
}

// discoverySnap is the policy hash and availability settings for one config
// generation. Browse checks reuse it instead of cloning the whole config.
type discoverySnap struct {
	gen             uint64
	policy          string
	avail           config.Availability
	usenet, torrent bool
	ready           bool
	legacyPolicy    bool
}

func New(d Deps) (*Service, error) {
	if d.DB == nil || d.Config == nil || d.Feeds == nil || d.Catalog == nil || d.Validator == nil {
		return nil, errors.New("availability: missing dependencies")
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	s := &Service{
		db:            d.DB,
		cfg:           d.Config,
		d:             d,
		now:           d.Now,
		log:           d.Logger,
		filmReviewFor: filmReviewFor,
		verdictQueue:  verdictQueue{behind: true},
		rowLimit:      retainedRows,
		wake:          make(chan struct{}, 1),
		revisitWake:   make(chan struct{}, 1),
	}
	// Grandfather the existing catalogue once. The boundary stays fixed so
	// an episode covered by this policy never becomes visible by ageing out.
	cutoff := initialEpisodeGateCutoff(s.now()).Unix()
	fresh := false
	if err := d.DB.QueryRow(`SELECT cutoff_ts FROM availability_episode_gate WHERE id=1`).Scan(&cutoff); errors.Is(err, sql.ErrNoRows) {
		fresh = true
		_, _ = d.DB.Exec(`INSERT INTO availability_episode_gate(id,cutoff_ts) VALUES(1,?) ON CONFLICT(id) DO NOTHING`, cutoff)
		_ = d.DB.QueryRow(`SELECT cutoff_ts FROM availability_episode_gate WHERE id=1`).Scan(&cutoff)
	}
	s.episodeGateCutoff.Store(cutoff)
	s.storedShownDates = s.readStoredDates
	since, saved := loadDueEpisodesSince(d.DB, s.now(), fresh)
	s.due.saved = saved
	s.dueEpisodesSince.Store(since.Unix())
	s.noteBeginning(context.Background())
	s.bgCtx, s.bgStop = context.WithCancel(context.Background())
	s.verdictCtx, s.verdictStop = context.WithCancel(context.Background())
	if rows, err := d.DB.Query(`SELECT 1 FROM catalog_titles LIMIT 0`); err == nil {
		rows.Close()
		s.hasCatalogTitles = true
	}
	if rows, err := d.DB.Query(`SELECT 1 FROM availability_gate LIMIT 0`); err == nil {
		rows.Close()
		s.hasGateTable = true
	}
	if rows, err := d.DB.Query(`SELECT 1 FROM state_watch LIMIT 0`); err == nil {
		rows.Close()
		s.hasWatchState = true
	}
	if rows, err := d.DB.Query(`SELECT 1 FROM local_file_episodes LIMIT 0`); err == nil {
		rows.Close()
		s.hasLocalFiles = true
	}
	if rows, err := d.DB.Query(`SELECT 1 FROM availability_season_reveal LIMIT 0`); err == nil {
		rows.Close()
		s.hasSeasonRevealTable = true
	}
	if c, ok := d.Catalog.(interface{ SetConsoleAvailabilityPolicy(func() string) }); ok {
		c.SetConsoleAvailabilityPolicy(s.policy)
	}
	if s.hasGateTable {
		if c, ok := d.Catalog.(interface{ SetConsoleGateFilter(func() core.Filter) }); ok {
			c.SetConsoleGateFilter(func() core.Filter {
				f, _ := s.PagingFilter(context.Background(), core.Filter{})
				return f
			})
		}
	}
	if c, ok := d.Catalog.(interface{ SetConsoleGatePolicies(func() (string, string)) }); ok {
		c.SetConsoleGatePolicies(func() (string, string) {
			snap := s.discoverySnapshot()
			return hiddenPolicy(hiddenMovies, snap), hiddenPolicy(hiddenShows, snap)
		})
	}
	if c, ok := d.Catalog.(interface {
		SetReleaseGate(func(context.Context, core.Title) bool)
	}); ok {
		c.SetReleaseGate(func(ctx context.Context, t core.Title) bool {
			return len(s.FilterDiscovery(ctx, []core.Title{t})) == 1
		})
	}
	return s, nil
}

// Close stops background gate seeding and verdict writers.
func (s *Service) Close() {
	s.visibilityMu.Lock()
	s.closed = true
	s.visibilityMu.Unlock()
	s.bgStop()
	timer := time.AfterFunc(5*time.Second, s.verdictStop)
	s.bg.Wait()
	timer.Stop()
	s.verdictStop()
}

func (s *Service) encode(r core.Release) (string, error) {
	b, err := json.Marshal(r)
	if err != nil {
		return "", err
	}
	if s.d.Seal != nil {
		return s.d.Seal(string(b))
	}
	return string(b), nil
}
func (s *Service) decode(raw string) (core.Release, error) {
	var r core.Release
	var err error
	if s.d.Open != nil {
		raw, err = s.d.Open(raw)
		if err != nil {
			return r, err
		}
	}
	err = json.Unmarshal([]byte(raw), &r)
	switch {
	case err != nil || r.Name == "":
	case r.Info.Title == "":
		r.Info = releaseparse.Parse(r.Name)
	case r.Info.Group == "":
		// An earlier version may not have read it from this name.
		r.Info.Group = releaseparse.Parse(r.Name).Group
	}
	return r, err
}

func (s *Service) policy() string {
	mode := s.feedUpgradeState()
	settings, cfg, usenet, torrent := s.discoverySnapFull(mode)
	if mode != FeedUpgradeComplete {
		return settings
	}
	return computeGatePolicy(settings, usenet, torrent, s.feedsForUpgradeState(mode), cfg.IndexerIDs)
}

func (s *Service) policyForConfig(c config.Config, mode FeedUpgradeState) string {
	if s.d.ConfigGeneration == nil {
		return settingsPolicyForUpgrade(c, mode)
	}
	gen := s.d.ConfigGeneration()
	s.snapMu.RLock()
	if s.snap.ready && s.snap.gen == gen && s.snap.legacyPolicy == (mode != FeedUpgradeComplete) {
		stamp := s.snap.policy
		s.snapMu.RUnlock()
		return stamp
	}
	s.snapMu.RUnlock()
	stamp := settingsPolicyForUpgrade(c, mode)
	if s.d.ConfigGeneration() == gen {
		s.snapMu.Lock()
		if !(s.snap.ready && s.snap.gen == gen && s.snap.legacyPolicy == (mode != FeedUpgradeComplete)) {
			s.snap = discoverySnap{gen: gen, policy: stamp, avail: c.Availability, usenet: settingsUsable(c, ""), torrent: settingsUsable(c, core.ProtocolTorrent), ready: true, legacyPolicy: mode != FeedUpgradeComplete}
		} else {
			stamp = s.snap.policy
		}
		s.snapMu.Unlock()
	}
	return stamp
}

// discoverySnap reads the config once per generation. A browse of many rows
// used to clone it on every visibility check.
func (s *Service) discoverySnapFull(mode FeedUpgradeState) (string, config.Availability, bool, bool) {
	if s.d.ConfigGeneration == nil {
		c := s.cfg()
		return settingsPolicyForUpgrade(c, mode), c.Availability, settingsUsable(c, ""), settingsUsable(c, core.ProtocolTorrent)
	}
	gen := s.d.ConfigGeneration()
	s.snapMu.RLock()
	if s.snap.ready && s.snap.gen == gen && s.snap.legacyPolicy == (mode != FeedUpgradeComplete) {
		stamp, avail, u, t := s.snap.policy, s.snap.avail, s.snap.usenet, s.snap.torrent
		s.snapMu.RUnlock()
		return stamp, avail, u, t
	}
	s.snapMu.RUnlock()
	c := s.cfg()
	u, t := settingsUsable(c, ""), settingsUsable(c, core.ProtocolTorrent)
	if s.d.ConfigGeneration() != gen {
		return settingsPolicyForUpgrade(c, mode), c.Availability, u, t
	}
	stamp := settingsPolicyForUpgrade(c, mode)
	s.snapMu.Lock()
	if !(s.snap.ready && s.snap.gen == gen && s.snap.legacyPolicy == (mode != FeedUpgradeComplete)) {
		s.snap = discoverySnap{gen: gen, policy: stamp, avail: c.Availability, usenet: u, torrent: t, ready: true, legacyPolicy: mode != FeedUpgradeComplete}
	} else {
		stamp = s.snap.policy
		c.Availability = s.snap.avail
		u, t = s.snap.usenet, s.snap.torrent
	}
	s.snapMu.Unlock()
	return stamp, c.Availability, u, t
}

func (s *Service) discoverySnap() (string, config.Availability) {
	stamp, avail, _, _ := s.discoverySnapFull(s.feedUpgradeState())
	return stamp, avail
}

func settingsPolicyForUpgrade(c config.Config, mode FeedUpgradeState) string {
	if mode != FeedUpgradeComplete {
		return legacySettingsPolicy(c)
	}
	return settingsPolicy(c)
}

// legacySettingsPolicy is the stamp 0.4.1 wrote for these settings, byte for
// byte: the update finds the stored copies by it. A field that 0.4.1 did not
// know must stay out, or every stored copy counts as unchecked again.
func legacySettingsPolicy(c config.Config) string {
	usenet, _ := json.Marshal(c.Usenet.WithoutStreamParallelism())
	// Quotes inside a value are escaped, so this only ever meets the field.
	for _, unknown := range []string{`,"metered":false`, `,"metered":true`} {
		usenet = bytes.ReplaceAll(usenet, []byte(unknown), nil)
	}
	return hashSettings("source-suitability-v2", c.Quality, c.Resolver, json.RawMessage(usenet), c.Debrid, c.Indexers)
}

func settingsPolicy(c config.Config) string {
	q := c.Quality
	q.Profiles = slices.Clone(q.Profiles)
	for i := range q.Profiles {
		q.Profiles[i].Import = nil
	}
	q.Rules = slices.Clone(q.Rules)
	for i := range q.Rules {
		q.Rules[i].From = nil
		q.Rules[i].Name = ""
		q.Rules[i].Devices = slices.Clone(q.Rules[i].Devices)
		for j := range q.Rules[i].Devices {
			q.Rules[i].Devices[j].Label = ""
		}
	}
	r, u, d := c.Resolver, c.Usenet, c.Debrid
	formats := slices.Clone(r.CustomFormats)
	for i := range formats {
		// A manually defined format can use its name as its ID.
		formats[i].ID = cmp.Or(formats[i].ID, formats[i].Name)
		formats[i].Name, formats[i].ManagedBy = "", ""
	}
	health := u.ReleaseHealth
	health.Report, health.PlayEvents = nil, nil
	var usenet []config.UsenetProvider
	for _, p := range u.Providers {
		if p.Enabled && p.Host != "" {
			p.Name, p.Username, p.Password = "", "", ""
			p.MinIdle, p.Connections, p.Priority, p.Port = 0, 0, 0, 0
			p.TLS = false
			usenet = append(usenet, p)
		}
	}
	var debrid []config.DebridProvider
	if c.Availability.Debrid {
		for _, p := range d.Providers {
			if p.Enabled && p.APIKey != "" {
				p.Name, p.APIKey = "", ""
				p.ThroughputMbps, p.Priority = 0, 0
				debrid = append(debrid, p)
			}
		}
	}
	inputs := []any{"source-suitability-v3", q.Profiles, q.Rules, q.Default, q.DefaultAway, q.DefaultLimits, q.DefaultAwayLimits,
		c.Catalog.Language, r.HardSubtitles, r.BlockedGroups, r.BlockedTerms, formats, r.HealthSamples,
		health, u.Repair, usenet, debrid, d.CachedOnly, d.RealDebridSkipAddNames}
	// Empty and in-order select the same routing. Preserve their existing
	// stamp while distinguishing the shared balanced routing policy.
	if u.Balanced() {
		inputs = append(inputs, config.UsenetLoadBalanced)
	}
	return hashSettings(inputs...)
}

func hashSettings(inputs ...any) string {
	b, _ := json.Marshal(inputs)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (s *Service) budgets() config.Availability {
	_, raw := s.discoverySnap()
	var caps []config.IndexerCap
	if s.d.Feeds != nil {
		for _, f := range s.feedSources() {
			if !selected(raw.IndexerIDs, f.ID) {
				continue
			}
			caps = append(caps, config.IndexerCap{ID: f.ID, DailyLimit: f.DailyLimit, Unlimited: f.UnlimitedDailyLimit, PageMax: f.PageMax})
		}
	}
	return raw.Resolved(caps)
}

func selected(ids []string, id string) bool {
	if len(ids) == 0 {
		return true
	}
	for _, x := range ids {
		if x == id {
			return true
		}
	}
	return false
}
func (s *Service) usable(protocol string) bool {
	return settingsUsable(s.cfg(), protocol)
}

func settingsUsable(c config.Config, protocol string) bool {
	switch protocol {
	case core.ProtocolTorrent:
		if !c.Availability.Debrid {
			return false
		}
		for _, p := range c.Debrid.Providers {
			if p.Enabled && p.APIKey != "" {
				return true
			}
		}
	case core.ProtocolHTTP, "direct":
		return true
	case "", "usenet":
		for _, p := range c.Usenet.Providers {
			if p.Enabled && p.Host != "" {
				return true
			}
		}
	}
	return false
}

func (s *Service) playableGateActive(cfg config.Availability) bool {
	moviePlayable := cfg.ModeFor(hiddenMovies) == config.ModePlayable && !cfg.DisableMovieEvidenceGate
	showPlayable := cfg.ModeFor(hiddenShows) == config.ModePlayable
	return moviePlayable || showPlayable
}

func (s *Service) checksEnabled(cfg config.Availability) bool {
	return cfg.Verify || (cfg.Monitor && s.playableGateActive(cfg))
}

func (s *Service) needsPlayableGate(t core.Title, now time.Time, cfg config.Availability) bool {
	if t.ManualType != "" || t.Key.Kind() == core.KindLocal {
		return false
	}
	switch t.Type {
	case core.TypeMovie:
		if cfg.ModeFor(hiddenMovies) != config.ModePlayable || cfg.DisableMovieEvidenceGate {
			return false
		}
		if cfg.DigitalDateEvidence && !t.HomeReleased.IsZero() && !catalog.HomeReleaseAdmission(t.HomeReleased, cfg.HomeReleaseOffsetDays).After(now) {
			return false
		}
		return evidenceWindow(t, now, cfg)
	case core.TypeEpisode:
		return cfg.ModeFor(hiddenShows) == config.ModePlayable && (!t.IsReleased(now) || t.Released.After(s.gateCutoff()))
	default:
		return false
	}
}

// uncheckedRest is how long a copy that needs no check rests. Each look writes its row,
// and a server can hold tens of thousands. Only another date of the title can bring the
// need back: a change of the settings looks at every copy again (wakeRested).
func uncheckedRest(t core.Title, now time.Time) time.Duration {
	if !t.IsReleased(now) {
		if out := t.Released.Sub(now); out > 0 {
			return min(max(out, time.Minute), positiveCheckAge)
		}
		return positiveCheckAge
	}
	if now.Sub(t.Released) > 180*24*time.Hour {
		return 24 * time.Hour
	}
	return positiveCheckAge
}

func (s *Service) verifyTitle(ctx context.Context, key core.RatingKey, now time.Time) (*core.Title, error) {
	t, err := s.d.Catalog.CachedTitle(ctx, key)
	if err == nil && t != nil {
		return t, nil
	}
	if !errors.Is(err, core.ErrNotFound) || key.Kind() != core.KindEpisode || key.Allocated() || key.Season() != 1 || key.Episode() != 1 || key.TMDB() <= 0 || key.TMDB() >= 100_000_000 {
		return t, err
	}
	showKey := core.ShowKey(key.TMDB())
	show, serr := s.d.Catalog.CachedTitle(ctx, showKey)
	if serr != nil || show == nil || show.Type != core.TypeShow || show.Key.Kind() != core.KindShow || show.Key.Allocated() ||
		show.Adult || !show.IsReleased(now) || (show.IDs.TMDB != 0 && show.IDs.TMDB != key.TMDB()) ||
		(show.EpisodeOrder.Source != "" && (show.EpisodeOrder.Source != core.MetadataTMDB || show.EpisodeOrder.Kind != core.OrderAired)) {
		return nil, err
	}
	if c, ok := s.d.Catalog.(interface {
		CachedDiscoveryEpisodes(context.Context, []core.RatingKey) (map[core.RatingKey][]core.Title, error)
	}); ok {
		children, cerr := c.CachedDiscoveryEpisodes(ctx, []core.RatingKey{showKey})
		if cerr != nil {
			return nil, cerr
		}
		if len(children[showKey]) > 0 {
			return nil, err
		}
	}
	ep := core.Title{
		Key: key, Type: core.TypeEpisode, EpisodeOrder: show.EpisodeOrder,
		ShowKey: show.Key, ShowIDs: show.IDs, ShowTitle: show.Title,
		ShowOriginalTitle: show.OriginalTitle, ShowEnglishTitle: show.EnglishTitle, ShowYear: show.Year,
		ShowEpisodeCount: show.LeafCount, Season: 1, Episode: 1, Released: show.Released, Language: show.Language,
	}
	return &ep, nil
}

// withReleaseDates reads the release dates of a recent film that has copies but
// was never asked about, or whose cinema dates aren't stored. Without an answer its copies are judged as usual.
func (s *Service) withReleaseDates(ctx context.Context, t *core.Title, now time.Time) *core.Title {
	if !releasepolicy.MoviePublicationFor(t, now).AskFirst() {
		return t
	}
	dated, _ := s.readReleaseDates(ctx, t)
	return dated
}

// readReleaseDates asks for a film's dates again, as often as the catalogue allows. An
// error tells that no answer came; the title is still the stored one.
func (s *Service) readReleaseDates(ctx context.Context, t *core.Title) (*core.Title, error) {
	c, ok := s.d.Catalog.(interface {
		ReadReleaseDates(context.Context, core.RatingKey) (*core.Title, error)
	})
	if !ok {
		return t, nil
	}
	dated, err := c.ReadReleaseDates(ctx, t.Key)
	if err != nil || dated == nil {
		return t, err
	}
	return dated, nil
}

// RequestDiscoverySeed records demand for discovery seeding on the next
// background cycle. Cluster bus handlers can call it without doing any I/O.
func (s *Service) RequestDiscoverySeed() { s.discoveryDemand.Store(true) }

func (s *Service) noteDiscoveryDemand() {
	s.RequestDiscoverySeed()
	if s.d.ReportDiscoveryDemand == nil {
		return
	}
	previous := s.discoveryReport.Load()
	now := time.Now().Unix()
	if now-previous < int64(time.Minute/time.Second) || !s.discoveryReport.CompareAndSwap(previous, now) {
		return
	}
	s.visibilityMu.Lock()
	defer s.visibilityMu.Unlock()
	if s.closed {
		return
	}
	s.bg.Go(func() {
		ctx, cancel := context.WithTimeout(s.bgCtx, 5*time.Second)
		defer cancel()
		s.d.ReportDiscoveryDemand(ctx)
	})
}

func (s *Service) Run(ctx context.Context) {
	if done := s.startSeasonRevisits(ctx); done != nil {
		defer func() { <-done }()
	}
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-s.wake:
		}
		if err := s.cycle(ctx, false); err != nil && !benign(err) {
			s.log.Warn("availability cycle failed", "error", err)
		}
		s.startDueSearches(ctx)
		timer.Reset(time.Minute)
	}
}

// Cycle explicitly runs release maintenance, including discovery seeding.
func (s *Service) Cycle(ctx context.Context) error {
	if err := s.cycle(ctx, true); err != nil {
		return err
	}
	before := s.dueCopies.Load()
	if err := s.SearchDueEpisodes(ctx); err != nil && !benign(err) {
		return err
	}
	if s.dueCopies.Load() == before && !s.discoverySnapshot().searchesForEpisodes {
		return nil
	}
	return s.cycle(ctx, false)
}

// startDueSearches searches beside the cycles, so that a slow source holds up no check:
// what somebody has opened is shown as soon as its copy is there.
func (s *Service) startDueSearches(ctx context.Context) {
	if a := s.discoverySnapshot().availability; !s.settled() || !s.canSearchForEpisodes(a) && !s.canSearchForFilms(a) {
		return
	}
	s.visibilityMu.Lock()
	defer s.visibilityMu.Unlock()
	if s.closed {
		return
	}
	s.bg.Go(func() {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		defer context.AfterFunc(s.bgCtx, cancel)()
		before := s.dueCopies.Load()
		if err := s.SearchDueEpisodes(ctx); err != nil && !benign(err) {
			s.log.Warn("due episodes not searched", "error", err)
		}
		if s.dueCopies.Load() != before {
			s.wakeUp()
		}
	})
}

func (s *Service) wakeUp() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Service) settled() bool {
	if s.d.Settled == nil {
		return true
	}
	select {
	case <-s.d.Settled:
		return true
	default:
		return false
	}
}

// polled reports whether a feed is read while the household watches its feeds: it has
// recent releases, and is one of those that were chosen.
func polled(cfg config.Availability, f core.ReleaseFeed) bool {
	return f.Supported && selected(cfg.IndexerIDs, f.ID)
}

// PolledFeeds are the feeds that are read while the household watches its feeds.
func (s *Service) PolledFeeds() []core.ReleaseFeed {
	cfg := s.cfg().Availability
	return slices.DeleteFunc(slices.Clone(s.feedSources()), func(f core.ReleaseFeed) bool { return !polled(cfg, f) })
}

func (s *Service) cycle(ctx context.Context, seedDiscovery bool) error {
	if !s.runMu.TryLock() {
		return nil
	}
	defer s.runMu.Unlock()
	ctx = core.WithPatientAnswers(ctx)
	// The check of saved releases reads all that are due. Behind the server it
	// waits for the first pages after a start; the next cycle does it.
	verify := seedDiscovery || s.settled()
	if _, err := s.carryStamps(ctx); err != nil && !benign(err) {
		s.log.Warn("stamps of an earlier version not carried over", "error", err)
	}
	seedDiscovery = s.discoveryDemand.Swap(false) || seedDiscovery
	_, cfg := s.discoverySnap()
	// What the feeds bring meanwhile has its keys, and leaves the old rows alone.
	if _, err := s.keyRows(ctx); err != nil && !benign(err) {
		s.log.Warn("retained releases were not indexed", "error", err)
	}
	if seedDiscovery && !s.cacheSeeded {
		s.backfillConsoleEvidence(ctx)
		if err := s.seedCached(ctx); err != nil {
			return err
		}
		s.cacheSeeded = true
	}
	if cfg.Monitor {
		live := s.budgets()
		feeds := s.feedSources()
		type due struct {
			f         core.ReleaseFeed
			at        int64
			scheduled bool
		}
		var work []due
		for _, f := range feeds {
			if !polled(cfg, f) {
				continue
			}
			st, err := s.feedState(ctx, f)
			if err != nil {
				return err
			}
			// Head polls run on the feed's interval. An open gap (or
			// catch-up) continues every minute in between, within the
			// allowance left after today's head polls.
			scheduled := st.polled == 0 || schedule.Due(s.now(), time.Unix(st.polled, 0), headPollInterval(f, live, st, s.now()))
			resume := !scheduled && st.gap && !f.SinglePage && schedule.Due(s.now(), time.Unix(st.checked, 0), time.Minute)
			if resume = resume && !s.now().Before(s.feedRests[f.ID]); resume {
				if resume, err = s.pageRoom(ctx, f, live); err != nil {
					return err
				}
				if !resume {
					if err := s.notePagesUsedUp(ctx, f); err != nil {
						return err
					}
				}
			}
			if scheduled || resume {
				work = append(work, due{f, st.checked, scheduled})
			}
		}
		began := s.now().Unix()
		sort.SliceStable(work, func(i, j int) bool { return work[i].at < work[j].at })
		for _, w := range work {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if _, cur := s.discoverySnap(); !cur.Monitor {
				break
			}
			err := s.syncFeed(ctx, w.f, w.scheduled)
			if errors.Is(err, core.ErrBudgetExhausted) {
				// Asked before the poll is marked as made: that is how it was refused.
				if room, e := s.pageRoom(ctx, w.f, live); e != nil {
					return e
				} else if !room {
					if e := s.notePagesUsedUp(ctx, w.f); e != nil {
						return e
					}
				}
			}
			if w.scheduled {
				if e := s.markPolled(ctx, w.f); e != nil {
					return e
				}
			}
			delete(s.feedRests, w.f.ID)
			if err != nil {
				// A gap waits for the next poll then, or it would be asked for every minute.
				if s.feedRests == nil {
					s.feedRests = map[string]time.Time{}
				}
				s.feedRests[w.f.ID] = s.now().Add(pollInterval(w.f, live))
				if benign(err) {
					continue // A paused indexer must not starve other feeds.
				}
				kind := newznab.FailureKind(err)
				if errors.Is(err, errFeedEmptied) {
					kind = "empty answer"
				}
				s.log.Warn("release feed sync failed", "source", logredact.IndexerRef(w.f.ID), "reason", safeReason(err), "kind", kind)
			}
		}
		if len(work) > 0 {
			if err := s.tellBrought(ctx, began); err != nil && !benign(err) {
				s.log.Warn("what feeds brought was not told of", "error", err)
			}
		}
	}
	if err := s.showOwnEpisodes(ctx); err != nil && !benign(err) {
		s.log.Warn("episodes in own folders not shown", "error", err)
	}
	if err := s.keepShownByDate(ctx); err != nil && !benign(err) {
		s.log.Warn("shown episodes not noted", "error", err)
	}
	if s.checksEnabled(cfg) {
		if err := s.readFeedAgain(ctx); err != nil && !benign(err) {
			s.log.Warn("stored releases not read again", "error", err)
		}
		if err := s.readSeasonParts(ctx); err != nil && !benign(err) {
			s.log.Debug("parts of a season not read", "error", err)
		}
	}
	if s.hasGateTable && s.checksEnabled(cfg) {
		if err := s.judgeOpenFilmsAgain(ctx); err != nil && !benign(err) {
			s.log.Warn("open films not judged again", "error", err)
		}
		if err := s.judgeOpenEpisodesAgain(ctx); err != nil && !benign(err) {
			s.log.Warn("open episodes not judged again", "error", err)
		}
	}
	// Also where nothing is checked: what is shown is decided here and nowhere else.
	if s.hasGateTable && (s.checksEnabled(cfg) || s.playableGateActive(cfg)) && s.settled() {
		if err := s.reviewAllCarriedGates(ctx); err != nil && !benign(err) {
			s.log.Warn("availability gate review failed", "error", err)
		}
	}
	if verify {
		if err := s.judgeMarksAgain(ctx); err != nil && !benign(err) {
			s.log.Warn("marks of an earlier version not judged", "error", err)
		}
		if err := s.reviewFilms(ctx); err != nil && !benign(err) {
			s.log.Warn("film copies not judged", "error", err)
		}
	}
	if verify && s.checksEnabled(cfg) {
		if err := s.wakeRested(ctx, cfg); err != nil && !benign(err) {
			s.log.Warn("resting copies wait for the changed settings", "error", err)
		}
		if err := s.verify(ctx); err != nil && !benign(err) {
			return err
		}
	}
	return nil
}

type queued struct {
	id                              string
	key                             core.RatingKey
	source, generation, raw, policy string
	attempts                        int
	revision                        int64
	checkAt                         int64
	checkResult, checkScope         string
	firstSeen                       int64
	lastAttempt                     int64 // when it was last checked
	invalidated                     bool
	recovery                        bool
	waiting                         bool // a title that isn't shown before this check
}

const (
	maxVerifyPasses  = 4
	verifyScanLimit  = 256
	verifyBatchLimit = 24
)

// filmKeysSQL is a release of a film.
var filmKeysSQL = fmt.Sprintf("(release.rating_key>=%d AND release.rating_key<%d)", int64(core.MovieKey(0)), int64(core.ShowKey(0)))

func (s *Service) verify(parent context.Context) error {
	if s.d.VerifyContext != nil {
		ctx, release := s.d.VerifyContext(parent)
		defer release()
		parent = ctx
	}
	freeOnly := false
	s.titleChecks = map[core.RatingKey]int{}
	for range maxVerifyPasses {
		if parent.Err() != nil {
			return parent.Err()
		}
		if _, cfg := s.discoverySnap(); !s.checksEnabled(cfg) {
			return nil
		}
		more, err := s.verifyPass(parent, freeOnly)
		if errors.Is(err, core.ErrBudgetExhausted) && !freeOnly {
			freeOnly = true
			continue
		}
		if err != nil || !more {
			return err
		}
	}
	return nil
}

func unverifiableHTTPStream(r core.Release, protocol string) bool {
	return protocol == core.ProtocolHTTP && (r.StreamOnDemand || r.StreamURL == "")
}

func (s *Service) verifyPass(parent context.Context, freeOnly bool) (bool, error) {
	input, ok, err := s.checkInput(parent)
	if err != nil || !ok {
		return false, err
	}
	policy, cfg := input.policy, input.availability
	nowTime := input.now
	now := nowTime.Unix()
	gp := input.gatePolicy
	gateExclude := ""
	if s.hasGateTable && gp != "" {
		if cfg.Verify {
			gateExclude = " AND NOT (EXISTS (SELECT 1 FROM availability_gate ago WHERE ago.rating_key=release.rating_key AND ago.closed=0 AND ago.source_id<>'" +
				searchEvidenceSource + "' LIMIT 1 OFFSET 0) AND " + store.AvailabilityGateNotClosedSQL("release.rating_key") + ")"
		} else {
			// A title shown before a check is still checked, and goes again when
			// every real copy is missing (copiesDecide).
			decide := fmt.Sprintf("(release.rating_key<%d", int64(core.ShowKey(0)))
			if s.hasCatalogTitles {
				decide += fmt.Sprintf(" OR EXISTS (SELECT 1 FROM catalog_titles shown WHERE shown.key=release.rating_key AND shown.released_ts>%d LIMIT 1 OFFSET 0)", nowTime.Add(-episodeCopiesDecide).Unix())
			}
			gateExclude = " AND (NOT " + store.AvailabilityGateVisibleSQL("release.rating_key") + " OR " + decide + `) AND NOT EXISTS (
 SELECT 1 FROM availability_gate ago WHERE ago.rating_key=release.rating_key AND ago.closed=0 AND ago.source_id<>'` + searchEvidenceSource + "' LIMIT 1 OFFSET 0))"
		}
	}
	sources := map[string]core.ReleaseFeed{}
	var generations []string
	var args []any
	addSource := func(f core.ReleaseFeed) {
		sources[f.ID] = f
		generations = append(generations, "(source_id=? AND generation=?)")
		args = append(args, f.ID, f.Generation)
	}
	for _, f := range input.sources.all {
		if selected(cfg.IndexerIDs, f.ID) {
			addSource(f)
		}
	}
	if len(cfg.IndexerIDs) == 0 {
		addSource(core.ReleaseFeed{ID: "probe", Name: "probe", Generation: "probe", Supported: true})
	}
	current := "FALSE"
	if len(generations) > 0 {
		current = "(" + strings.Join(generations, " OR ") + ")"
	}

	var used int64
	err = s.db.QueryRowContext(parent, `SELECT used FROM availability_budget WHERE day=? AND resource='checks'`, nowTime.UTC().Format("2006-01-02")).Scan(&used)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	budgetFull := freeOnly || used >= int64(cfg.Checks)
	where := "next_check<=?"
	args = append(args, invalidatedSourceReason, now, now)
	if s.lastVerifyPolicy != policy {
		// Reuse still-fresh checks on a policy change. Recovery of older
		// descriptors and retired sources only considers rows already due.
		where = "(next_check<=? OR policy<>?)"
		args = append(args, policy)
	}
	args = append(args, now-int64(positiveCheckAge.Seconds()))
	if gateExclude != "" {
		args = append(args, gp)
	}
	// All copies of a hidden film are judged together first, and TMDB is asked if
	// nothing speaks for them. Until then the film takes no place here.
	reviewed := ""
	if s.filmsInReview && s.hasGateTable && gp != "" {
		keys := make([]core.RatingKey, 0, len(s.filmsReviewed))
		for key := range s.filmsReviewed {
			keys = append(keys, key)
		}
		source, encoded := s.discoveryKeys(keys)
		reviewed = " AND (NOT " + filmKeysSQL + " OR " + store.AvailabilityGateVisibleSQL("release.rating_key") + " OR release.rating_key IN (" + source + "))"
		args = append(args, gp, encoded)
	}
	queuePriority := "priority"
	if s.hasCatalogTitles {
		// Use keyed lookups on the due queue so existing observations pick up
		// the show's popularity and new air dates without a catalogue backfill.
		queuePriority = `COALESCE((
 SELECT COALESCE(show.popularity,episode.popularity) +
 CASE WHEN episode.released_ts>? AND episode.released_ts<=? THEN 15 ELSE 0 END
 FROM catalog_titles AS episode LEFT JOIN catalog_titles AS show ON show.key=episode.show_key
 WHERE episode.key=candidate.rating_key AND episode.type='episode'
 ),priority)`
		args = append(args, input.episodeGateCutoff.Unix(), now)
	}
	// What nobody sees yet goes before the later checks of what is shown, and before
	// another look for a missing copy.
	shown := "0"
	if s.hasGateTable && gp != "" {
		shown = "CASE WHEN candidate.check_result='unavailable' OR " + store.AvailabilityGateVisibleSQL("candidate.rating_key") + " THEN 1 ELSE 0 END"
		args = append(args, gp)
	}
	args = append(args, verifyScanLimit, verifyScanLimit)
	// Rank and cap recovery separately so retired or outdated rows cannot
	// hide a current candidate for the same title or fill its scan batch.
	// Rotate equally ranked titles and load payloads only for the capped batches.
	rows, err := s.db.QueryContext(parent, `WITH due AS (
 SELECT id,rating_key,source_id,generation,policy,attempts,revision,check_at,check_result,check_scope,
        protocol,priority,first_seen,last_seen,verified_at,`+current+` AS current_generation, (reason=?) AS invalidated, (next_check<=?) AS due_now
 FROM availability_releases AS release WHERE `+where+`
 ), classified AS (
 SELECT due.*, (due_now AND (NOT current_generation OR invalidated)) AS recovery FROM due
 ), candidates AS (
 SELECT id,rating_key,source_id,generation,policy,attempts,revision,check_at,check_result,check_scope,invalidated,recovery,priority,first_seen,
 ROW_NUMBER() OVER (PARTITION BY recovery,rating_key ORDER BY
 CASE WHEN recovery THEN 0 WHEN check_result='verified' AND check_at>? THEN 1 WHEN verified_at=0 THEN 2 ELSE 3 END,attempts,last_seen DESC,id) AS position
 FROM classified AS release WHERE (recovery OR (current_generation`+gateExclude+`))`+reviewed+`
 ), ranked AS (
 SELECT candidate.*, `+queuePriority+` AS queue_priority, `+shown+` AS shown,
 COALESCE((SELECT MAX(CASE WHEN last_attempt_at>0 THEN last_attempt_at
                           WHEN check_at>0 THEN check_at ELSE first_seen END)
 FROM availability_releases AS tried WHERE tried.rating_key=candidate.rating_key
 AND (last_attempt_at>0 OR attempts>0 OR check_at>0)),0) AS last_title_attempt
 FROM candidates AS candidate WHERE position=1
 ), current_batch AS (
 SELECT * FROM ranked WHERE NOT recovery ORDER BY shown,queue_priority DESC,last_title_attempt,first_seen DESC,rating_key LIMIT ?
 ), recovery_batch AS (
 SELECT * FROM ranked WHERE recovery ORDER BY queue_priority DESC,last_title_attempt,first_seen DESC,rating_key LIMIT ?
 )
 SELECT work.id,work.rating_key,work.source_id,work.generation,release.payload,work.policy,work.attempts,
        work.revision,work.check_at,work.check_result,work.check_scope,work.invalidated,work.recovery,work.first_seen,release.last_attempt_at
 FROM (SELECT * FROM current_batch UNION ALL SELECT * FROM recovery_batch) AS work
 JOIN availability_releases AS release ON release.id=work.id AND release.rating_key=work.rating_key AND release.source_id=work.source_id
 ORDER BY work.recovery,work.shown,work.queue_priority DESC,work.last_title_attempt,work.first_seen DESC,work.rating_key`, args...)
	if err != nil {
		return false, err
	}
	var work []queued
	var currentScanned, recoveryScanned int
	for rows.Next() {
		var q queued
		if err = rows.Scan(&q.id, &q.key, &q.source, &q.generation, &q.raw, &q.policy, &q.attempts, &q.revision, &q.checkAt, &q.checkResult, &q.checkScope, &q.invalidated, &q.recovery, &q.firstSeen, &q.lastAttempt); err != nil {
			rows.Close()
			return false, err
		}
		work = append(work, q)
		if q.recovery {
			recoveryScanned++
		} else {
			currentScanned++
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return false, err
	}
	if len(work) == 0 {
		if !budgetFull {
			s.lastVerifyPolicy = policy
		}
		return false, nil
	}
	defer s.clearVisibility()
	budgetBlocked := false
	// Preflight locally before spending any provider calls. Deferred rows move
	// out of the queue so disabled sources cannot starve useful candidates.
	retryWithoutGate := false
	var eligible []queued
	checkingTitle := make(map[core.RatingKey]bool)
	var cacheWork []queued
	cacheTargets := make(map[queued]spendingTarget)
	fileTargets := make(map[queued]*core.ReleaseTarget)
	fresh := map[core.RatingKey]bool{}
	for _, k := range s.verifiedKeys(parent) {
		fresh[k] = true
	}
	for _, q := range work {
		// Current candidates get first use of the provider batch. Keep
		// processing recovery rows for local policy decisions when it fills.
		checkSlot := len(eligible) < verifyBatchLimit && !checkingTitle[q.key]
		if !q.recovery && !checkSlot {
			continue
		}
		f, ok := sources[q.source]
		if !ok {
			if err := s.dropDueObservation(parent, q, policy, now); err != nil {
				return false, err
			}
			retryWithoutGate = true
			continue
		}
		r, e := s.decode(q.raw)
		if e != nil {
			if err := s.deferObservation(parent, q, policy, now+3600); err != nil {
				return false, err
			}
			continue
		}
		protocol := cmp.Or(r.Protocol, f.Protocol)
		if protocol == core.ProtocolHTTP || protocol == core.ProtocolTorrent {
			r.Protocol = protocol
		}
		t, e := s.verifyTitle(parent, q.key, nowTime)
		if e != nil || t == nil || t.Adult {
			if err := s.deferObservation(parent, q, policy, now+3600); err != nil {
				return false, err
			}
			continue
		}
		gateOpen := s.isGateOpenFor(parent, gp, q.key, cfg.Verify || copiesDecide(t, nowTime))
		titleChecked := gateOpen || (fresh[q.key] && !s.hasGateTable)
		olderGeneration := f.Generation != q.generation
		if titleChecked && !olderGeneration && !q.invalidated {
			if err := s.deferObservation(parent, q, policy, now+int64(positiveCheckAge.Seconds())); err != nil {
				return false, err
			}
			continue
		}
		t = s.withReleaseDates(parent, t, nowTime)
		// Only content-addressed torrents can be checked across generations.
		// An old grab or stream link still needs a current descriptor.
		checkable := s.usable(protocol) && !unverifiableHTTPStream(r, protocol) &&
			(protocol != core.ProtocolTorrent || r.InfoHash != "" && s.hasTorrentCacheCheck()) &&
			(!olderGeneration || protocol == core.ProtocolTorrent)
		canCheck := checkable && !titleChecked && (cfg.Verify || s.needsPlayableGate(*t, nowTime, cfg)) &&
			(t.IsReleased(nowTime) || t.Type == core.TypeEpisode)
		metered := protocol != core.ProtocolHTTP && protocol != core.ProtocolTorrent
		// A film or an episode with a real copy that isn't shown yet is checked at
		// once, outside the daily allowance.
		waiting := s.hasGateTable && !titleChecked && !olderGeneration && (t.IsReleased(nowTime) || t.Type == core.TypeEpisode) && s.usable(protocol) &&
			(q.checkResult != "unavailable" || freshCopy(q, r, nowTime)) && s.needsPlayableGate(*t, nowTime, cfg) && !s.isGateOpen(parent, gp, q.key)
		judgeCtx := parent
		if olderGeneration || !canCheck || !checkSlot || budgetFull && metered && !waiting {
			// Recovery has no allowance for new title metadata lookups.
			judgeCtx = core.WithLocalResponse(parent)
		}
		accepted, reason, e := s.d.Validator.FeedCandidate(judgeCtx, t, seenCopy(t, r, q))
		if e != nil && parent.Err() == nil {
			// One title that can't be judged now doesn't hold up the others.
			if err := s.deferObservation(parent, q, policy, now+600); err != nil {
				return false, err
			}
			continue
		}
		if e != nil {
			return false, e
		}
		if reason != "" {
			_, e = s.completeObservation(parent, q, "policy", reason, "", policy, 0, s.askAgainAt(parent, t, seenCopy(t, r, q), reason, nowTime).Unix(), 0)
			if e != nil {
				return false, e
			}
			retryWithoutGate = true
			continue
		}
		if !canCheck {
			rest := uncheckedRest(*t, nowTime)
			if titleChecked || !checkable {
				rest = max(rest, positiveCheckAge)
			}
			rest = q.restFor(rest, nowTime)
			if err := s.deferObservation(parent, q, policy, nowTime.Add(rest).Unix()); err != nil {
				return false, err
			}
			continue
		}
		if !olderGeneration && q.policy != policy && q.checkScope == input.checkScopes.forProtocol(protocol) {
			reused, err := s.reuseCheck(parent, q, r, input)
			if err != nil {
				return false, err
			}
			if reused {
				if q.checkResult == "unavailable" {
					retryWithoutGate = true
				}
				continue
			}
		}
		if budgetFull && metered && !waiting {
			// The day's allowance is given out bit by bit: a new title takes the
			// next one within the hour, a check of an old one can wait.
			rest := time.Hour
			if !s.needsPlayableGate(*t, nowTime, cfg) {
				rest = positiveCheckAge
			}
			if used >= int64(cfg.Checks) {
				rest = min(positiveCheckAge, nowTime.UTC().Truncate(24*time.Hour).Add(24*time.Hour).Sub(nowTime))
			}
			rest = q.restFor(rest, nowTime)
			if err := s.deferObservation(parent, q, policy, nowTime.Add(rest).Unix()); err != nil {
				return false, err
			}
			continue
		}
		if !checkSlot {
			continue
		}
		if waiting && metered && cfg.Checks <= 0 {
			// The owner wants no checks: the real copy is enough.
			if err := s.openUnchecked(parent, gp, t, nowTime); err != nil {
				return false, err
			}
			if err := s.deferObservation(parent, q, policy, now+3600); err != nil {
				return false, err
			}
			continue
		}
		if waiting && metered {
			if s.titleChecks[q.key] >= realCopyChecks {
				continue // the next cycle goes on
			}
			s.titleChecks[q.key]++
			q.waiting = true
		}
		eligible = append(eligible, q)
		checkingTitle[q.key] = true
		if protocol == core.ProtocolTorrent && r.InfoHash != "" {
			cacheWork = append(cacheWork, q)
			cacheTargets[q] = spendingTarget{title: *t, releaseName: r.Name}
			fileTargets[q] = accepted.Target
		}
	}
	work = eligible
	if len(work) == 0 {
		return true, nil
	}
	if len(cacheWork) > 0 && s.hasTorrentCacheCheck() {
		type cacheResult struct {
			cached, definitive bool
			files              [][]debrid.File
		}
		results := make(map[queued]cacheResult, len(cacheWork))
		for len(cacheWork) > 0 {
			if parent.Err() != nil {
				return false, parent.Err()
			}
			if _, c := s.discoverySnap(); !s.checksEnabled(c) {
				return false, nil
			}
			batchSize := len(cacheWork)
			if s.d.Active != nil && s.d.Active() {
				batchSize = 1
			}
			batch := cacheWork[:batchSize]
			cacheWork = cacheWork[batchSize:]
			hashes := make([]string, 0, batchSize)
			for _, q := range batch {
				r, _ := s.decode(q.raw)
				hashes = append(hashes, r.InfoHash)
			}
			opCtx, op := s.startSpending(parent, "cache", "")
			bctx, cancel := context.WithTimeout(s.budgetContext(opCtx, verifyCheck), 15*time.Second)
			cached, files, definitive := func() (map[string]bool, map[string][][]debrid.File, bool) {
				defer cancel()
				return s.checkTorrentCache(bctx, hashes)
			}()
			answers := make([]spendingAnswer, 0, batchSize)
			for i, q := range batch {
				hash := strings.ToLower(hashes[i])
				isCached := cached[hashes[i]] || cached[hash]
				results[q] = cacheResult{isCached, definitive, files[hash]}
				answers = append(answers, spendingAnswer{target: cacheTargets[q], result: cacheSpendingResult(isCached, definitive)})
			}
			s.finishSpending(parent, op, answers)
		}
		if parent.Err() != nil {
			return false, parent.Err()
		}
		paused := false
		kept := work[:0]
		for _, q := range work {
			r, _ := s.decode(q.raw)
			f := sources[q.source]
			protocol := cmp.Or(r.Protocol, f.Protocol)
			if protocol != core.ProtocolTorrent {
				kept = append(kept, q)
				continue
			}
			result := results[q]
			var cacheRejection string
			if result.cached {
				cacheRejection = cachedTorrentRejection(cacheTargets[q].title, r, fileTargets[q], result.files, nowTime)
			}
			switch {
			case result.cached && cacheRejection == "":
				verifiedTS := s.now().Unix()
				retry := s.now().Add(6 * time.Hour).Unix()
				applied, e := s.completeObservation(parent, q, "verified", "Cached by a configured debrid provider", r.ID, policy, verifiedTS, retry, 1, savedSourceCheck{verifiedTS, "verified", input.checkScopes.torrent})
				if e != nil {
					return false, e
				}
				if applied {
					_ = s.openGate(parent, gp, q.key, q.source, verifiedTS)
					r.ID = q.id
					s.publishConsoleEvidence(parent, q.key, r, q.source, policy, 1)
				}
			case cacheRejection != "" || result.definitive:
				reason := cmp.Or(cacheRejection, "Not cached by the configured debrid providers")
				applied, e := s.completeObservation(parent, q, "unavailable", reason, r.ID, policy, 0, now+3600, 1, savedSourceCheck{now, "unavailable", input.checkScopes.torrent})
				if e != nil {
					return false, e
				}
				if applied {
					title := cacheTargets[q].title
					if err := s.hideUnavailable(parent, gp, &title); err != nil && !benign(err) {
						s.log.Warn("title without a copy not hidden", "error", err)
					}
					r.ID = q.id
					s.publishConsoleEvidence(parent, q.key, r, q.source, policy, 0)
				}
				retryWithoutGate = true
			default:
				if _, c := s.discoverySnap(); !s.checksEnabled(c) {
					paused = true
					continue
				}
				_, e := s.execPolicyWrite(parent, policy, `UPDATE availability_releases SET next_check=?,policy=?,last_attempt_at=? WHERE id=? AND rating_key=? AND source_id=? AND generation=? AND revision=?`,
					now+3600, policy, now, q.id, q.key, q.source, q.generation, q.revision)
				if e != nil {
					return false, e
				}
				retryWithoutGate = true
			}
		}
		if paused {
			return false, nil
		}
		work = kept
	}
	for _, q := range work {
		_, c := s.discoverySnap()
		if parent.Err() != nil {
			return false, parent.Err()
		}
		if !s.checksEnabled(c) {
			return false, nil
		}
		f, ok := sources[q.source]
		if !ok || f.Generation != q.generation || (q.source != "probe" && !selected(c.IndexerIDs, q.source)) {
			continue
		}
		r, e := s.decode(q.raw)
		if e != nil {
			return false, e
		}
		protocol := cmp.Or(r.Protocol, f.Protocol)
		if !s.usable(protocol) || protocol == core.ProtocolTorrent || unverifiableHTTPStream(r, protocol) {
			continue
		}
		t, e := s.verifyTitle(parent, q.key, s.now())
		if e != nil || t == nil || t.Adult || (!t.IsReleased(s.now()) && t.Type != core.TypeEpisode) || (!c.Verify && !s.needsPlayableGate(*t, s.now(), c)) {
			_ = s.deferObservation(parent, q, policy, now+3600)
			continue
		}
		if protocol == core.ProtocolHTTP {
			r.Protocol = protocol
		}
		posted := r.PubDate
		r, reason, e := s.d.Validator.FeedCandidate(parent, t, seenCopy(t, r, q))
		r.PubDate = posted
		var state string
		attempts := 1
		verified := int64(0)
		checkAt, checkResult, checkScope := q.checkAt, q.checkResult, q.checkScope
		retry := s.now().Add(6 * time.Hour).Unix()
		if e != nil {
			return false, e
		}
		if reason != "" {
			state = "policy"
			retry = s.askAgainAt(parent, t, seenCopy(t, r, q), reason, s.now()).Unix()
			retryWithoutGate = true
		} else {
			metered := protocol != core.ProtocolHTTP
			var checkDay string
			if metered && !q.waiting {
				if budgetFull {
					budgetBlocked = true
					continue
				}
				if checkDay, e = s.spendPaced(parent, "checks", 1, int64(c.Checks)); e != nil {
					if !errors.Is(e, core.ErrBudgetExhausted) {
						return false, e
					}
					budgetFull, budgetBlocked = true, true
					continue
				}
			}
			opCtx, op := s.startSpending(parent, "check", f.Name)
			if q.waiting {
				opCtx = context.WithValue(opCtx, waitingTitleKey{}, true)
			}
			ctx, stop := context.WithTimeout(s.budgetContext(opCtx, verifyCheck), 20*time.Second)
			e = func() error {
				defer stop()
				keepCheck := false
				defer func() {
					if metered {
						if keepCheck {
							op.add("check", "", 1)
						} else if !q.waiting {
							s.refundDay(parent, checkDay, "checks", 1)
						}
					}
				}()
				if err := parent.Err(); err != nil {
					return err
				}
				err := s.d.Validator.VerifyFeedCandidate(ctx, t, r)
				keepCheck = parent.Err() == nil && !errors.Is(err, core.ErrBudgetExhausted)
				return err
			}()
			s.finishSpending(parent, op, []spendingAnswer{{target: spendingTarget{title: *t, releaseName: r.Name}, result: spendingResult(e)}})
			if parent.Err() != nil {
				return false, parent.Err()
			}
			switch {
			case e == nil:
				state = "verified"
				verified = s.now().Unix()
				checkAt, checkResult, checkScope = verified, "verified", input.checkScopes.forProtocol(protocol)
				reason = "Source health checked for this title and quality policy"
			case errors.Is(e, core.ErrBudgetExhausted):
				attempts = 0
				state, reason = "unknown", safeReason(e)
				retry = s.now().Add(time.Hour).Unix()
				retryWithoutGate = true
			default:
				state = "unknown"
				reason = safeReason(e)
				gone := errors.Is(e, core.ErrCopyGone)
				if gone || errors.Is(e, core.ErrArticleMissing) || errors.Is(e, core.ErrReleaseRejected) || errors.Is(e, core.ErrNotCached) {
					state = "unavailable"
					// A target/policy rejection is not physical evidence about a source.
					if gone || errors.Is(e, core.ErrArticleMissing) || errors.Is(e, core.ErrNotCached) {
						checkAt, checkResult, checkScope = s.now().Unix(), state, input.checkScopes.forProtocol(protocol)
					}
				}
				// Recheck only discovered candidates, backing off repeated outcomes.
				wait := time.Duration(min(360, 5*(1<<min(q.attempts, 6)))) * time.Minute
				if gone || errors.Is(e, core.ErrArticleMissing) || q.checkResult == "unavailable" {
					wait = missingCopyRest(q, r, s.now())
				}
				retry = s.now().Add(wait).Unix()
				retryWithoutGate = true
			}
		}
		applied, err := s.completeObservation(parent, q, state, reason, r.ID, policy, verified, retry, attempts, savedSourceCheck{checkAt, checkResult, checkScope})
		if err != nil {
			return false, err
		}
		if !applied {
			continue
		}
		switch {
		case state == "verified":
			_ = s.openGate(parent, gp, q.key, q.source, verified)
		case state == "unknown" && q.waiting && q.checkResult != "unavailable":
			// No answer is not "missing": a real copy shows the title, and the
			// check comes later.
			_ = s.openUnchecked(parent, gp, t, s.now())
		case state == "unavailable":
			if err := s.hideUnavailable(parent, gp, t); err != nil && !benign(err) {
				s.log.Warn("title without a copy not hidden", "error", err)
			}
		}
		r.ID = q.id
		s.publishConsoleEvidence(parent, q.key, r, q.source, policy, -1)
	}
	if budgetBlocked {
		return false, core.ErrBudgetExhausted
	}
	if currentScanned < verifyScanLimit && recoveryScanned < verifyScanLimit && len(eligible) < verifyBatchLimit && !retryWithoutGate {
		if !budgetFull {
			s.lastVerifyPolicy = policy
		}
		return false, nil
	}
	return true, nil
}

// Observe reuses an actual successful resolver health check. Optimistic starts
// and prepared sessions without health evidence do not call this method.
func (s *Service) Observe(ctx context.Context, t *core.Title, r core.Release) {
	if complete := s.BeginObservation(ctx, t, r); complete != nil {
		complete(ctx, r)
	}
}

// BeginObservation captures the descriptor revision before playback checks it.
func (s *Service) BeginObservation(ctx context.Context, t *core.Title, r core.Release) func(context.Context, core.Release) error {
	if t == nil || t.Adult || (!t.IsReleased(s.now()) && t.Type != core.TypeEpisode) {
		return nil
	}
	if r.Info.Title == "" && r.Name != "" {
		r.Info = releaseparse.Parse(r.Name)
	}
	input := s.discoverySnapshot()
	f := input.sources.origin(r)
	attributable := f.ID != "" || input.sources.canUseProbeOrigin(r)
	if f.ID == "" && attributable {
		f = core.ReleaseFeed{ID: "probe", Name: cmp.Or(r.Indexer, "playback"), Generation: "probe", Protocol: r.Protocol, Supported: true}
	}
	policy, gp := input.policy, input.gatePolicy
	guard, args, captureErr := s.captureObservation(ctx, f, t.Key, r.ID)
	var revision int64
	var descriptorSaved bool
	return func(ctx context.Context, checked core.Release) error {
		if captureErr != nil || !attributable {
			return captureErr
		}
		if checked.Info.Title == "" && checked.Name != "" {
			checked.Info = releaseparse.Parse(checked.Name)
		}
		if !descriptorSaved {
			if season := releaseSeasonKey(t); season != 0 {
				s.RevealSeason(ctx, season)
			}
			_, reason, err := s.d.Validator.FeedCandidate(ctx, t, checked)
			if err != nil || reason != "" {
				return err
			}
			if r.ID == "" {
				err := s.openGate(ctx, gp, t.Key, cmp.Or(r.Indexer, "playback"), s.now().Unix())
				if errors.Is(err, store.ErrAvailabilityPolicyChanged) {
					return nil
				}
				return err
			}
			// Keep the descriptor identity from before the health check. Once
			// the descriptor lands, retry its downstream writes on that revision.
			digest := observationDigest(r)[:65] + releasePolicyDigest(checked)
			revision, err = s.writeObservation(ctx, f, *t, checked, policy, digest, guard, args...)
			if errors.Is(err, sql.ErrNoRows) || errors.Is(err, errFeedGenerationMigrated) || errors.Is(err, store.ErrAvailabilityPolicyChanged) {
				return nil // A newer descriptor or migrated generation superseded the checked one.
			}
			if err != nil {
				return err
			}
			descriptorSaved = true
		}
		defer s.clearVisibility()
		_, err := s.saveVerifiedRelease(ctx, f, *t, checked, revision, policy, playbackEvidenceReason, -1, gp, releaseCheckScopes(s.cfg()).forProtocol(cmp.Or(checked.Protocol, f.Protocol)))
		if errors.Is(err, store.ErrAvailabilityPolicyChanged) {
			return nil
		}
		return err
	}
}

// Candidates serves remembered descriptors locally; playback still applies its
// exact viewer/device policy and validates the selected source.
func (s *Service) Candidates(ctx context.Context, t *core.Title) []core.Release {
	return s.candidates(ctx, t.Key, "", 24, false)
}

// VersionCandidates uses the same saved descriptors as playback warming, but
// excludes mere observations. A positive cache verdict can also qualify a
// torrent; actual playback readiness is checked separately by the resolver.
func (s *Service) VersionCandidates(ctx context.Context, t *core.Title) []core.Release {
	if out, ok := s.versionCandidatesFromPage(ctx, t.Key); ok {
		return out
	}
	return s.candidates(ctx, t.Key, "", versionCandidateLimit, true)
}

// Candidate finds a persisted copy for a replayed explicit release selection.
func (s *Service) Candidate(ctx context.Context, key core.RatingKey, id string) (core.Release, bool) {
	if id != "" {
		for _, release := range s.candidates(ctx, key, id, 24, false) {
			if release.ID == id {
				return release, true
			}
		}
	}
	return core.Release{}, false
}

func (s *Service) candidates(ctx context.Context, key core.RatingKey, id string, limit int, versions bool) []core.Release {
	args := []any{key}
	filter := "a.rating_key=?"
	if id != "" {
		filter += " AND a.id=?"
		args = append(args, id)
	}
	if versions {
		policy := s.policy()
		filter += ` AND ((` + versionCandidateVerified + `) OR
			(a.protocol='torrent' AND EXISTS (
				SELECT 1 FROM catalog_release_evidence ev
				WHERE ` + versionCandidateEvidence + `
			)))`
		args = append(args, policy, policy, s.now().Unix())
	}
	allowed, args := candidateSourceFilter("", s.candidateSources(), args)
	args = append(args, limit)
	order := `a.verified_at DESC,a.last_seen DESC`
	if versions {
		// The bounded set must not rotate when a recheck refreshes
		// verified_at or a search refreshes last_seen: the oldest saved
		// copies stay in it, and the id breaks every tie.
		order = versionCandidateOrder
	}
	rows, err := s.db.QueryContext(ctx, `SELECT a.payload FROM availability_releases a WHERE `+filter+` AND `+allowed+` ORDER BY `+order+` LIMIT ?`, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []core.Release
	for rows.Next() {
		var raw string
		if rows.Scan(&raw) != nil {
			continue
		}
		if r, e := s.decode(raw); e == nil {
			out = append(out, r)
		}
	}
	if err := rows.Err(); err != nil {
		s.log.Warn("availability candidates not fully loaded", "err", err)
	}
	return out
}

// Invalidate retracts positive evidence on that release when playback or the
// owner invalidates a source so ranking/search move on to alternatives. It
// never closes availability_gate once a title's gate has opened.
func (s *Service) Invalidate(ctx context.Context, id string) {
	s.invalidateConsoleEvidence(ctx, id)
	changed, err := s.invalidateReleaseRows(ctx, id)
	if err != nil {
		s.log.Debug("availability invalidation failed", "error", err)
	} else if changed {
		s.clearVisibility()
	}
}

const invalidatedSourceReason = "Source health invalidated; awaiting a fresh check"

const invalidateReleaseSQL = `UPDATE availability_releases
SET revision=revision+1,verified_at=0,check_at=0,check_result='',check_scope='',state='unknown',reason='` + invalidatedSourceReason + `',next_check=0
WHERE `

func (s *Service) invalidateReleaseRows(ctx context.Context, id string) (bool, error) {
	// Use both indexes and revise each matching row once in the same transaction.
	tx, finish, err := store.BeginJoinedTx(ctx, s.db)
	if err != nil {
		return false, err
	}
	defer finish()
	direct, err := tx.ExecContext(ctx, invalidateReleaseSQL+`id=?`, id)
	if err != nil {
		return false, err
	}
	checked, err := tx.ExecContext(ctx, invalidateReleaseSQL+`checked_id=? AND id<>?`, id, id)
	if err != nil {
		return false, err
	}
	nDirect, err := direct.RowsAffected()
	if err != nil {
		return false, err
	}
	nChecked, err := checked.RowsAffected()
	if err != nil {
		return false, err
	}
	return nDirect+nChecked > 0, tx.Commit()
}

// Empty digests on upgraded observations are unknown, never trusted as a
// match. Their first ordinary write computes the canonical digest while policy
// triggers continue fencing their payload changes throughout the upgrade.
func releasePolicyDigest(r core.Release) string {
	b, _ := json.Marshal(r)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
