package cachefill

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// WatchReader deliberately cannot write history. Preloading is never a view.
type WatchReader interface {
	History(context.Context, int64, time.Time, int) ([]core.HistoryEntry, error)
	InProgress(context.Context, int64, int) ([]core.WatchStatus, error)
}

// continueAnchors is the source of the Home Continue Watching row: each
// show's most recently finished episode for one viewer. A show waiting for
// its next episode keeps its anchor, so the shelf keeps following it.
type continueAnchors interface {
	ContinueEpisodeAnchors(context.Context, int64, int) ([]core.HistoryEntry, error)
}

// continueHidden reports the shows a viewer removed from Continue Watching.
type continueHidden interface {
	ContinueHidden(context.Context, int64, []core.RatingKey) (map[core.RatingKey]bool, error)
}

// continueAnchorLimit matches the Home row's bounded anchor window.
const continueAnchorLimit = 200

type Selection struct {
	Key         core.RatingKey `json:"key"`
	Title       string         `json:"title"`
	Type        core.MediaType `json:"type"`
	Score       float64        `json:"score"`
	Catalogue   float64        `json:"catalogue"`
	Household   float64        `json:"household"`
	Reason      string         `json:"reason"`
	ReasonCodes []string       `json:"reasonCodes,omitempty"`
	ReasonArgs  map[string]int `json:"reasonArgs,omitempty"`
	State       string         `json:"state,omitempty"` // cached | queued | failed
}
type candidate struct {
	Title core.Title
	// priority is independent of popularity and owner blend weights.
	priority      int
	genreAffinity float64
	intent        *WarmIntent
	Selection
}

const (
	priorityCatalogue = iota
	priorityHousehold
	priorityWatchlist
	priorityPin
	priorityContinuation
)

type cursor struct {
	key      core.RatingKey
	at       time.Time
	resume   bool
	position episodePosition
}
type signals struct {
	started   map[core.RatingKey]bool
	frequency map[core.RatingKey]float64
	viewers   map[core.RatingKey]int
	cursors   map[core.RatingKey]map[int64]cursor
	resumes   map[core.RatingKey]bool
	// onDeck holds the shows on some household viewer's Continue Watching:
	// however long ago they were watched while the shelf follows the household,
	// and for a week otherwise.
	onDeck map[core.RatingKey]bool
	genres map[string]float64
	count  int
}

func contentAllowed(c config.Cache, k core.RatingKey) bool {
	return k.Kind() == core.KindMovie && c.PreloadContent != "tv" || k.Kind() == core.KindEpisode && c.PreloadContent != "movies"
}
func rootKey(k core.RatingKey) core.RatingKey {
	if k.Kind() == core.KindEpisode && !k.Allocated() {
		return core.ShowKey(k.TMDB())
	}
	return k
}

type episodePosition struct {
	show            core.RatingKey
	season, episode int
}

// episodePositions resolves a batch of episodes. Packed keys carry their own
// coordinates; allocated keys are read together from the catalogue, and an
// episode the catalogue does not hold is left out.
func (m *Manager) episodePositions(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]episodePosition, error) {
	out := make(map[core.RatingKey]episodePosition, len(keys))
	var allocated []core.RatingKey
	for _, k := range keys {
		if _, seen := out[k]; seen {
			continue
		}
		out[k] = episodePosition{}
		if k.Kind() == core.KindEpisode && k.Allocated() {
			allocated = append(allocated, k)
			continue
		}
		out[k] = episodePosition{rootKey(k), k.Season(), k.Episode()}
	}
	if len(allocated) == 0 {
		return out, nil
	}
	if batch, ok := m.deps.Catalog.(interface {
		CachedTitles(context.Context, []core.RatingKey) ([]core.Title, error)
	}); ok {
		titles, err := batch.CachedTitles(ctx, allocated)
		if err != nil {
			return nil, err
		}
		for _, t := range titles {
			out[t.Key] = episodePosition{t.ShowKey, t.Season, t.Episode}
		}
		return out, nil
	}
	for _, k := range allocated {
		t, err := m.deps.Catalog.CachedTitle(ctx, k)
		if err != nil && !errors.Is(err, core.ErrNotFound) {
			return nil, err
		}
		if err == nil && t != nil {
			out[k] = episodePosition{t.ShowKey, t.Season, t.Episode}
		}
	}
	return out, nil
}

// episodePosition uses projected catalogue coordinates for allocated episodes,
// whose keys carry no parent or ordinal information.
func (m *Manager) episodePosition(ctx context.Context, key core.RatingKey) episodePosition {
	if key.Kind() != core.KindEpisode || !key.Allocated() {
		return episodePosition{rootKey(key), key.Season(), key.Episode()}
	}
	title, err := m.deps.Catalog.CachedTitle(ctx, key)
	if err != nil || title == nil {
		return episodePosition{}
	}
	return episodePosition{title.ShowKey, title.Season, title.Episode}
}

func (c cursor) preferredTo(prev cursor, since, now time.Time) bool {
	if c.key == 0 || c.at.IsZero() || c.at.Before(since) || c.at.After(now) {
		return false
	}
	if !c.at.Equal(prev.at) {
		return c.at.After(prev.at)
	}
	if c.resume != prev.resume {
		return c.resume
	}
	if c.position.season != prev.position.season {
		return c.position.season > prev.position.season
	}
	if c.position.episode != prev.position.episode {
		return c.position.episode > prev.position.episode
	}
	return c.key > prev.key
}

func watchTime(p core.WatchStatus) time.Time {
	if p.LastViewedAt.IsZero() {
		return p.UpdatedAt
	}
	return p.LastViewedAt
}

func displayTitle(t core.Title) string {
	if t.Type == core.TypeEpisode {
		return fmt.Sprintf("%s · S%02dE%02d · %s", t.ShowTitle, t.Season, t.Episode, t.Title)
	}
	return t.Title
}

// householdScope is the viewer set to load before any chosen-viewer filter.
func householdScope(c config.Cache) string {
	if c.PreloadHouseholdScope == "viewers" {
		return "all"
	}
	return c.PreloadHouseholdScope
}

// household loads the viewers the shelf learns from.
func (m *Manager) household(ctx context.Context, cfg config.Cache) ([]core.User, error) {
	users, err := m.deps.Household(ctx, householdScope(cfg))
	if err != nil {
		return nil, fmt.Errorf("load cache household: %w", err)
	}
	users = slices.Clone(users)
	if cfg.PreloadHouseholdScope == "viewers" {
		// Chosen viewers are picked from every active viewer; a removed or
		// inactive one simply drops out.
		users = slices.DeleteFunc(users, func(u core.User) bool {
			return !slices.Contains(cfg.PreloadHouseholdViewers, u.ID)
		})
	}
	// Deterministic bounded work even on a heavily shared server.
	sort.Slice(users, func(i, j int) bool { return users[i].ID < users[j].ID })
	return users[:min(len(users), 64)], nil
}

func (m *Manager) learn(ctx context.Context, cfg config.Cache) (signals, error) {
	s := signals{started: map[core.RatingKey]bool{}, frequency: map[core.RatingKey]float64{}, viewers: map[core.RatingKey]int{}, cursors: map[core.RatingKey]map[int64]cursor{}, resumes: map[core.RatingKey]bool{}, onDeck: map[core.RatingKey]bool{}, genres: map[string]float64{}}
	if m.deps.State == nil || m.deps.Household == nil {
		return s, nil
	}
	users, err := m.household(ctx, cfg)
	if err != nil {
		return s, err
	}
	now := m.deps.Now()
	days := cfg.PreloadHistoryDays
	if days <= 0 {
		days = 90
	}
	since := now.Add(-time.Duration(days) * 24 * time.Hour)
	halfLife := min(30.0, max(1.0, float64(days)/3))
	seenUsers := map[int64]bool{}
	// Pinned titles alone keep the shelf small: without household preloading,
	// only what was watched in the last week counts as continuing.
	var anchors continueAnchors
	if followsHousehold(cfg) {
		anchors, _ = m.deps.State.(continueAnchors)
	}
	for _, u := range users {
		if seenUsers[u.ID] {
			continue
		}
		seenUsers[u.ID] = true
		history, err := m.deps.State.History(ctx, u.ID, since, 2000)
		if err != nil {
			return s, fmt.Errorf("read household history: %w", err)
		}
		progress, err := m.deps.State.InProgress(ctx, u.ID, 200)
		if err != nil {
			return s, fmt.Errorf("read household progress: %w", err)
		}
		var deck []core.HistoryEntry
		if anchors != nil {
			if deck, err = anchors.ContinueEpisodeAnchors(ctx, u.ID, continueAnchorLimit); err != nil {
				return s, fmt.Errorf("read household continue watching: %w", err)
			}
		}
		view, err := m.viewerTitles(ctx, u.ID, deck, history, progress)
		if err != nil {
			return s, err
		}
		position := view.position
		// placed holds the shows whose cursor comes from Continue Watching.
		placed := map[core.RatingKey]bool{}
		for _, h := range deck {
			p := position(h.Key)
			if !h.Completed || h.Key.Kind() != core.KindEpisode || h.ViewedAt.After(now) || p.show == 0 {
				continue
			}
			// Newest first. Watch state can hold several for one show when it
			// could not tell their show, and Home keeps the first.
			if placed[p.show] {
				continue
			}
			s.onDeck[p.show] = true
			placed[p.show] = true
			s.setCursor(u.ID, cursor{key: h.Key, at: h.ViewedAt, position: p})
		}
		if anchors != nil {
			// Home shows a saved resume ahead of the next episode, at any age.
			resumed := map[core.RatingKey]bool{}
			for _, st := range progress {
				at, p := watchTime(st), position(st.Key)
				if st.Key.Kind() != core.KindEpisode || p.show == 0 || at.After(now) {
					continue
				}
				c := cursor{key: st.Key, at: at, resume: true, position: p}
				if resumed[p.show] && !c.preferredTo(s.cursors[p.show][u.ID], time.Time{}, now) {
					continue
				}
				resumed[p.show] = true
				placed[p.show] = true
				s.onDeck[p.show] = true
				s.setCursor(u.ID, c)
			}
		}
		active := false
		for _, h := range history {
			if !h.ViewedAt.Before(since) && !h.ViewedAt.After(now) {
				active = true
				break
			}
		}
		for _, p := range progress {
			at := watchTime(p)
			if !at.Before(since) && !at.After(now) {
				active = true
				break
			}
		}
		if !active {
			continue
		}
		s.count++
		own := map[core.RatingKey]float64{}
		daily := map[string]int{}
		setCursor := func(k core.RatingKey, p episodePosition, at time.Time, resume bool) {
			// Watch state is authoritative: an event for an episode since
			// marked unwatched must not move the viewer's place in the show.
			if k.Kind() != core.KindEpisode || p.show == 0 || placed[p.show] {
				return
			}
			c := cursor{key: k, at: at, resume: resume, position: p}
			if c.preferredTo(s.cursors[p.show][u.ID], since, now) {
				s.setCursor(u.ID, c)
			}
		}
		// History contains both start and completion events. Only completions
		// contribute frequency; a start must not double-count the same viewing.
		for _, h := range history {
			if h.ViewedAt.Before(since) || h.ViewedAt.After(now) {
				continue
			}
			if h.Key.Kind() != core.KindMovie && h.Key.Kind() != core.KindEpisode {
				continue
			}
			p := position(h.Key)
			k := p.show
			if k == 0 {
				continue
			}
			if !h.Completed {
				s.started[k] = true
				setCursor(h.Key, p, h.ViewedAt, true)
				continue
			}
			setCursor(h.Key, p, h.ViewedAt, false)
			bucket := fmt.Sprintf("%d/%s", k, h.ViewedAt.UTC().Format("2006-01-02"))
			daily[bucket]++
			// A bulk season scrobble or long binge cannot overwhelm everyone else.
			if daily[bucket] > 4 {
				continue
			}
			own[k] += math.Exp2(-now.Sub(h.ViewedAt).Hours() / 24 / halfLife)
		}
		for _, p := range progress {
			at := watchTime(p)
			if at.Before(since) || at.After(now) {
				continue
			}
			if p.Key.Kind() != core.KindMovie && p.Key.Kind() != core.KindEpisode {
				continue
			}
			ep := position(p.Key)
			if ep.show == 0 {
				continue
			}
			setCursor(p.Key, ep, at, true)
			s.resumes[p.Key] = true
			own[ep.show] += .5 * math.Exp2(-now.Sub(at).Hours()/24/halfLife)
		}
		for k, n := range own {
			// Saturate each viewer separately; one prolific viewer never gets
			// thousands of times the influence of another household member.
			s.frequency[k] += math.Log1p(min(8, n)) / math.Log(9)
			s.viewers[k]++
		}
	}
	if anchors == nil {
		activeSince := now.Add(-7 * 24 * time.Hour)
		for show, viewers := range s.cursors {
			for _, c := range viewers {
				if c.resume || !c.at.Before(activeSince) {
					s.onDeck[show] = true
				}
			}
		}
	}
	return s, nil
}

// learnGenres reads the household's titles to weigh catalogue candidates.
func (m *Manager) learnGenres(ctx context.Context, s signals) {
	for k, f := range s.frequency {
		t, err := m.deps.Catalog.CachedTitle(ctx, k)
		if err != nil || t == nil {
			continue
		}
		for _, g := range t.Genres {
			s.genres[g] += f / float64(max(1, len(t.Genres)))
		}
	}
}

func (s signals) setCursor(viewer int64, c cursor) {
	if s.cursors[c.position.show] == nil {
		s.cursors[c.position.show] = map[int64]cursor{}
	}
	s.cursors[c.position.show][viewer] = c
}

// viewerTitles is one viewer's resolved titles, without those they removed
// from Continue Watching.
type viewerTitles struct {
	positions map[core.RatingKey]episodePosition
	hidden    map[core.RatingKey]bool
}

// position is zero for a title that is unknown or that the viewer removed.
func (v viewerTitles) position(k core.RatingKey) episodePosition {
	p := v.positions[k]
	if v.hidden[p.show] {
		return episodePosition{}
	}
	return p
}

// viewerTitles resolves everything the shelf reads about one viewer in one
// catalogue read and one read of their removals, so a removed show cannot
// return through its history or saved progress.
func (m *Manager) viewerTitles(ctx context.Context, viewer int64, deck, history []core.HistoryEntry, progress []core.WatchStatus) (viewerTitles, error) {
	keys := make([]core.RatingKey, 0, len(deck)+len(history)+len(progress))
	for _, h := range deck {
		keys = append(keys, h.Key)
	}
	for _, h := range history {
		keys = append(keys, h.Key)
	}
	for _, p := range progress {
		keys = append(keys, p.Key)
	}
	var v viewerTitles
	var err error
	if v.positions, err = m.episodePositions(ctx, keys); err != nil {
		return v, fmt.Errorf("read household episodes: %w", err)
	}
	hider, ok := m.deps.State.(continueHidden)
	if !ok {
		return v, nil
	}
	seen := map[core.RatingKey]bool{}
	var roots []core.RatingKey
	for _, p := range v.positions {
		if p.show != 0 && !seen[p.show] {
			seen[p.show] = true
			roots = append(roots, p.show)
		}
	}
	if len(roots) == 0 {
		return v, nil
	}
	if v.hidden, err = hider.ContinueHidden(ctx, viewer, roots); err != nil {
		return v, fmt.Errorf("read household continue watching: %w", err)
	}
	return v, nil
}

// continuing is a title some household viewer is partway through or a show on
// their Continue Watching.
func (s signals) continuing(key core.RatingKey) bool { return s.resumes[key] || s.onDeck[key] }

func (s signals) direct(t core.Title) float64 {
	return .7*(1-math.Exp(-s.frequency[t.Key])) + .3*float64(s.viewers[t.Key])/float64(max(1, s.count))
}

func (s signals) affinity(t core.Title) float64 {
	maxGenre := 0.0
	for _, v := range s.genres {
		maxGenre = max(maxGenre, v)
	}
	affinity := 0.0
	for _, g := range t.Genres {
		if maxGenre > 0 {
			affinity += s.genres[g] / maxGenre
		}
	}
	return affinity / float64(max(1, len(t.Genres)))
}

func (s signals) householdReason(key core.RatingKey) (string, []string, map[string]int) {
	viewers := max(1, s.viewers[key])
	return fmt.Sprintf("Recent viewing from %d household viewer(s)", viewers), []string{"household-viewing"}, map[string]int{"viewers": viewers}
}

// episodeCandidates turns a show's planned episodes into candidates, each
// ranked a little below the one before it.
func (s signals) episodeCandidates(c candidate, eps []core.Title) []candidate {
	out := make([]candidate, 0, len(eps))
	for i, t := range eps {
		ec := c
		ec.Title = t
		ec.Selection.Key = t.Key
		ec.Selection.Title = displayTitle(t)
		ec.Selection.Type = core.TypeEpisode
		ec.Score *= math.Pow(.92, float64(i))
		ec.ReasonCodes = append([]string(nil), c.ReasonCodes...)
		ec.ReasonArgs = maps.Clone(c.ReasonArgs)
		if len(s.cursors[c.Title.Key]) > 0 {
			ec.Reason += " · next in a household viewing sequence"
			ec.ReasonCodes = append(ec.ReasonCodes, "next-in-sequence")
		} else {
			ec.Reason += " · series opening"
			ec.ReasonCodes = append(ec.ReasonCodes, "series-opening")
		}
		if s.resumes[t.Key] {
			ec.Reason = "Continue an in-progress episode · " + c.Reason
			ec.ReasonCodes = append(ec.ReasonCodes, "continue-in-progress")
		}
		out = append(out, ec)
	}
	return out
}

type selectionPlan struct {
	Candidates []candidate
	// Window holds every episode a followed show should keep, of which an
	// owed plan fetches only some.
	Window           map[core.RatingKey]bool
	Shows            map[core.RatingKey]bool
	UnavailableShows map[core.RatingKey]bool
	CompletionError  error
	CatalogueAfter   map[core.MediaType]core.RatingKey
	// Following holds the planned shows on a household viewer's Continue
	// Watching, whose new episodes the shelf fetches as they become playable.
	Following map[core.RatingKey]bool
	// OwedLater holds owed keys whose show could not be read this time.
	OwedLater map[core.RatingKey]bool
}

// with adds the plan of the followed shows to the plan of the titles kept warm.
func (p selectionPlan) with(followed selectionPlan) selectionPlan {
	followed.Candidates = append(p.Candidates, followed.Candidates...)
	maps.Copy(followed.Shows, p.Shows)
	maps.Copy(followed.UnavailableShows, p.UnavailableShows)
	return followed
}

func (m *Manager) selectCandidates(ctx context.Context, cfg config.Cache, pageLimit int, intents ...WarmIntent) (selectionPlan, error) {
	return m.planTitles(ctx, cfg, pageLimit, false, intents...)
}

// planTitles ranks what the shelf should hold. With keptOnly it plans the titles
// that the owner keeps warm and nothing else, and leaves the shown selection alone.
func (m *Manager) planTitles(ctx context.Context, cfg config.Cache, pageLimit int, keptOnly bool, intents ...WarmIntent) (selectionPlan, error) {
	s, err := m.learn(ctx, cfg)
	if err != nil {
		return selectionPlan{}, err
	}
	m.learnGenres(ctx, s)
	now := m.deps.Now()
	order := core.SortPopularity
	if cfg.PreloadSource == "recent" {
		order = core.SortReleased
	}
	types := []core.MediaType{core.TypeMovie, core.TypeShow}
	if cfg.PreloadContent == "movies" {
		types = []core.MediaType{core.TypeMovie}
	}
	if cfg.PreloadContent == "tv" {
		types = []core.MediaType{core.TypeShow}
	}
	roots := map[core.RatingKey]core.Title{}
	var catalogueAfter map[core.MediaType]core.RatingKey
	if !keptOnly && cfg.CataloguePreload() && cfg.SpeculativeWarming != "off" && cfg.PreloadEnabled {
		pageLimit = max(1, pageLimit)
		catalogueAfter = make(map[core.MediaType]core.RatingKey, len(types))
		m.mu.Lock()
		after := maps.Clone(m.catalogueAfter)
		m.mu.Unlock()
		for _, typ := range types {
			q := core.BrowseQuery{Filter: core.Filter{Type: typ}, Sort: order, Desc: true, AfterKey: after[typ], Limit: pageLimit, NoTotal: true}
			page, err := m.deps.Catalog.Browse(ctx, q)
			if errors.Is(err, core.ErrSeekUnavailable) && q.AfterKey != 0 {
				q.AfterKey = 0
				page, err = m.deps.Catalog.Browse(ctx, q)
			}
			if err != nil {
				return selectionPlan{}, fmt.Errorf("browse preload catalogue: %w", err)
			}
			if n := len(page.Items); n >= pageLimit {
				catalogueAfter[typ] = page.Items[n-1].Key
			}
			for _, t := range page.Items {
				if t.Type == typ && !t.Adult && t.IsReleased(now) {
					roots[t.Key] = t
				}
			}
		}
	}
	// Household favourites need not appear in the top catalogue page.
	householdKeys := maps.Clone(s.started)
	for k := range s.frequency {
		householdKeys[k] = true
	}
	// Continue Watching has no age limit, so it may add shows that the
	// learning window did not see.
	maps.Copy(householdKeys, s.onDeck)
	for k := range householdKeys {
		if keptOnly || (!cfg.PreloadEnabled || cfg.SpeculativeWarming == "off") && !s.continuing(k) {
			continue
		}
		if _, ok := roots[k]; ok {
			continue
		}
		t, err := m.deps.Catalog.CachedTitle(ctx, k)
		if err != nil || t == nil || t.Adult || !t.IsReleased(now) {
			continue
		}
		if t.Type == core.TypeMovie && cfg.PreloadContent != "tv" || t.Type == core.TypeShow && cfg.PreloadContent != "movies" {
			roots[k] = *t
		}
	}
	unavailableShows := map[core.RatingKey]bool{}
	pinned := map[core.RatingKey]bool{}
	for _, k := range cfg.KeepWarmTitles {
		pinned[k] = true
		t, err := m.deps.Catalog.CachedTitle(ctx, k)
		switch {
		case err != nil && !errors.Is(err, core.ErrNotFound):
			delete(roots, k)
			unavailableShows[k] = true
		case err == nil && t != nil && !t.Adult && t.IsReleased(now):
			roots[k] = *t
		default:
			delete(roots, k)
		}
	}
	weight := .65
	if cfg.PreloadHouseholdWeight != nil {
		weight = float64(*cfg.PreloadHouseholdWeight) / 100
	}
	var ranked []candidate
	for _, t := range roots {
		// Scores must be comparable across pages and passes.
		cat := 0.0
		switch cfg.PreloadSource {
		case "popular":
			popularity := math.Log1p(max(0, t.Popularity))
			cat = popularity / (1 + popularity)
		case "recent":
			yearsFrom2020 := float64(t.Released.Year()-2020) + float64(t.Released.YearDay())/366
			cat = 1 / (1 + math.Exp(-yearsFrom2020/10))
		}
		household := s.direct(t)
		affinity := s.affinity(t)
		reason := "Catalogue popularity"
		codes := []string{"catalogue-popularity"}
		args := map[string]int{}
		if cfg.PreloadSource == "recent" {
			reason = "Recent release"
			codes = []string{"recent-release"}
		}
		priority := priorityCatalogue
		score := 0.0
		if cfg.CataloguePreload() {
			score = (1-weight*.35)*cat + weight*.35*affinity
		}
		if cfg.CataloguePreload() && weight > 0 && affinity > 0 {
			reason = "Matches household genre interests"
			codes = []string{"household-genres"}
		}
		if householdKeys[t.Key] {
			priority = priorityHousehold
			score = household
			reason, codes, args = s.householdReason(t.Key)
		}
		if pinned[t.Key] {
			priority = priorityPin
			reason = "Owner pin"
			codes = []string{"owner-pin"}
		}
		if s.continuing(t.Key) {
			priority = priorityContinuation
		}
		ranked = append(ranked, candidate{Title: t, priority: priority, genreAffinity: affinity, Selection: Selection{Key: t.Key, Title: displayTitle(t), Type: t.Type, Score: 100 * score, Catalogue: 100 * cat, Household: 100 * household, Reason: reason, ReasonCodes: codes, ReasonArgs: args}})
	}
	sortCandidates(ranked)
	var out []candidate
	householdShows := 0
	plannedShows, following := map[core.RatingKey]bool{}, map[core.RatingKey]bool{}
	for _, c := range ranked {
		if c.Title.Type == core.TypeMovie || c.Title.Type == core.TypeEpisode {
			out = append(out, c)
			continue
		}
		// Household history has its own work bound. Catalogue shows are
		// already bounded by their page and continue on later passes.
		if c.priority != priorityCatalogue {
			if householdShows >= 500 {
				continue
			}
			householdShows++
		}
		eps, err := m.episodeWindow(ctx, c.Title, s.cursors[c.Title.Key], cfg)
		if err != nil {
			if ctx.Err() != nil {
				return selectionPlan{}, ctx.Err()
			}
			unavailableShows[c.Title.Key] = true
			m.deps.Logger.Debug("skip preload episode metadata", "key", c.Key, "err", err)
			continue
		}
		plannedShows[c.Title.Key] = true
		if s.onDeck[c.Title.Key] {
			following[c.Title.Key] = true
		}
		out = append(out, s.episodeCandidates(c, eps)...)
	}
	var completionErr error
	if len(intents) > 0 {
		watchlist, ackErr, err := m.watchlistCandidates(ctx, cfg, intents)
		if err != nil {
			return selectionPlan{CompletionError: ackErr}, err
		}
		completionErr = ackErr
		out = append(out, watchlist...)
	}
	sortCandidates(out)
	if keptOnly {
		return selectionPlan{Candidates: out, Shows: plannedShows, UnavailableShows: unavailableShows, CompletionError: completionErr}, ctx.Err()
	}
	// Preview the highest-ranked entry for each title. Keep the full plan
	// so coverage requests and each viewer's intent still reach the fill pass.
	const previewLimit = 12
	preview := make([]Selection, 0, min(previewLimit, len(out)))
	seen := make(map[core.RatingKey]bool, cap(preview))
	for _, c := range out {
		if seen[c.Key] {
			continue
		}
		seen[c.Key] = true
		preview = append(preview, c.Selection)
		if len(preview) == previewLimit {
			break
		}
	}
	if err := ctx.Err(); err != nil {
		return selectionPlan{CompletionError: completionErr}, err
	}
	emptyReason := ""
	if len(preview) == 0 {
		switch {
		case cfg.SpeculativeWarming == "off":
			emptyReason = "no-requested-titles"
		case !cfg.CataloguePreload():
			emptyReason = "household-empty"
		default:
			emptyReason = "no-eligible-titles"
		}
	}
	selectedAt := m.deps.Now()
	m.mu.Lock()
	m.status.LastSelectedAt = &selectedAt
	m.status.EmptySelectionReason = emptyReason
	m.status.DeferredReason = ""
	m.status.Selection = preview
	m.status.Viewers = s.count
	m.mu.Unlock()
	return selectionPlan{Candidates: out, Shows: plannedShows, UnavailableShows: unavailableShows, CompletionError: completionErr, CatalogueAfter: catalogueAfter, Following: following}, nil
}
func sortCandidates(v []candidate) {
	sort.SliceStable(v, func(i, j int) bool {
		if v[i].priority != v[j].priority {
			return v[i].priority > v[j].priority
		}
		if v[i].intent != nil && v[j].intent != nil && !v[i].intent.Added.Equal(v[j].intent.Added) {
			return v[i].intent.Added.After(v[j].intent.Added)
		}
		if v[i].Score != v[j].Score {
			return v[i].Score > v[j].Score
		}
		if v[i].genreAffinity != v[j].genreAffinity {
			return v[i].genreAffinity > v[j].genreAffinity
		}
		return v[i].Selection.Key < v[j].Selection.Key
	})
}

func (m *Manager) showSeasons(ctx context.Context, show core.RatingKey) ([]core.Title, error) {
	seasons, err := m.deps.Catalog.Children(ctx, show)
	if err != nil {
		return nil, err
	}
	sort.Slice(seasons, func(i, j int) bool { return seasons[i].Season < seasons[j].Season })
	return seasons, nil
}

func (c cursor) includesSeason(season core.Title, now time.Time) bool {
	return season.Season > 0 && season.Season >= c.position.season && season.IsReleased(now)
}

func (c cursor) includesEpisode(ep core.Title, show core.RatingKey, now time.Time) bool {
	if ep.Type != core.TypeEpisode || ep.Adult || !ep.IsReleased(now) || ep.Season <= 0 || ep.Episode <= 0 ||
		(ep.ShowKey != 0 && ep.ShowKey != show) {
		return false
	}
	return ep.Season > c.position.season ||
		ep.Season == c.position.season && (ep.Episode > c.position.episode || ep.Episode == c.position.episode && c.resume)
}

// unfinished drops the episodes this viewer has already watched, as Home does
// when it looks for the next one.
func (m *Manager) unfinished(ctx context.Context, viewer int64, at cursor, eps []core.Title) ([]core.Title, error) {
	state, ok := m.deps.State.(interface {
		GetMany(context.Context, int64, []core.RatingKey) (map[core.RatingKey]core.WatchStatus, error)
	})
	if !ok || viewer == 0 || len(eps) == 0 {
		return eps, nil
	}
	keys := make([]core.RatingKey, len(eps))
	for i, ep := range eps {
		keys[i] = ep.Key
	}
	statuses, err := state.GetMany(ctx, viewer, keys)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(eps, func(ep core.Title) bool {
		st := statuses[ep.Key]
		return st.ContinueFinished() && !st.CurrentResume() && !(at.resume && ep.Key == at.key)
	}), nil
}

// episodeWindow merges each viewer's continuation fairly, with a shared
// per-show ceiling. A new show starts at its first regular aired episode.
// Fetching season metadata is bounded, and never resolves/downloads media.
func (m *Manager) episodeWindow(ctx context.Context, show core.Title, positions map[int64]cursor, cfg config.Cache) ([]core.Title, error) {
	limit := cfg.PreloadEpisodesAhead
	if limit <= 0 {
		limit = 3
	}
	seasons, err := m.showSeasons(ctx, show.Key)
	if err != nil {
		return nil, err
	}
	now := m.deps.Now()
	type viewerCursor struct {
		cursor
		viewer int64
	}
	var cursors []viewerCursor
	for viewer, p := range positions {
		if p.key != 0 && p.position.show == 0 {
			p.position = m.episodePosition(ctx, p.key)
		}
		if p.key != 0 && p.position.show != show.Key {
			continue
		}
		cursors = append(cursors, viewerCursor{p, viewer})
	}
	sort.Slice(cursors, func(i, j int) bool {
		if !cursors[i].at.Equal(cursors[j].at) {
			return cursors[i].at.After(cursors[j].at)
		}
		return cursors[i].key < cursors[j].key
	})
	if len(cursors) == 0 {
		cursors = []viewerCursor{{}}
	}
	cache := map[core.RatingKey][]core.Title{}
	fetches := 0
	queues := make([][]core.Title, len(cursors))
	for i, p := range cursors {
		for _, season := range seasons {
			if !p.includesSeason(season, now) {
				continue
			}
			eps, ok := cache[season.Key]
			if !ok {
				if fetches >= 12 {
					break
				}
				fetches++
				eps, err = m.deps.Catalog.Children(ctx, season.Key)
				if err != nil {
					return nil, err
				}
				sort.Slice(eps, func(i, j int) bool { return eps[i].Episode < eps[j].Episode })
				cache[season.Key] = eps
			}
			var ahead []core.Title
			for _, ep := range eps {
				if p.includesEpisode(ep, show.Key, now) {
					ahead = append(ahead, ep)
				}
			}
			ahead, err = m.unfinished(ctx, p.viewer, p.cursor, ahead)
			if err != nil {
				return nil, err
			}
			for _, ep := range ahead {
				ep.ShowKey = show.Key
				ep.ShowTitle = show.Title
				queues[i] = append(queues[i], ep)
				if len(queues[i]) >= limit {
					break
				}
			}
			if len(queues[i]) >= limit {
				break
			}
		}
	}
	out := make([]core.Title, 0, limit)
	seen := map[core.RatingKey]bool{}
	for n := 0; n < limit && len(out) < limit; n++ {
		for _, q := range queues {
			if n < len(q) && !seen[q[n].Key] {
				out = append(out, q[n])
				seen[q[n].Key] = true
			}
			if len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}
