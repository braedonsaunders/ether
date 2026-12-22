package keep

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A season search asks the sources once for a whole season and makes a
// candidate list of the packs and single episodes for every kept episode of
// it, each by its own keep's profile. A person starts it from one of the
// episodes; nothing here starts one by itself.
//
// The season has one row with each release once. An episode's row only names
// the releases in its order, with the tokens to pick them by, so a pack is not
// stored again for each episode, and the title's own candidate list
// (candidates.go) stays as it is. The later work on whole seasons reads the
// same rows by show and season.
//
// started_at is committed before the first request leaves. For seasonRest
// after it nobody searches the season again, on any node and whatever came of
// that search, unless the episode asked for was not part of it.

// ErrNoSeason refuses a season search for a title that has no season the
// sources can be asked for: a film, a special, or a show that goes by date.
var ErrNoSeason = errors.New("keep: the title has no season to search")

const (
	// seasonStep is the keep version that adds the two tables.
	seasonStep = 31
	// seasonRest is how long a season is not searched again.
	seasonRest = 10 * time.Minute
	// seasonDeadline covers the search (its own 30 s), the account reading,
	// the ranking for each episode and the save. After it a search that left
	// no result has ended without one.
	seasonDeadline    = 55 * time.Second
	maxSeasonEpisodes = 100
	maxSeasonReleases = 400
	maxSeasonBytes    = 512 << 10
)

// How the last search of a season stands.
const (
	SeasonSearching = "searching"
	SeasonDone      = "done"
	SeasonFailed    = "failed"
)

// What is known of a pack's episodes (Pack.Contents).
const (
	PackNamed   = "named"   // its name lists them
	PackKnown   = "known"   // a stored file list has them
	PackUnknown = "unknown" // its name says no more than the season
)

// Place is an account that has a torrent.
type Place struct {
	Account  string `json:"account"` // the configured provider ID
	Finished bool   `json:"finished"`
	// Name and Service are the account's own name and its service. They are
	// not stored: a response takes them from the configuration of the moment.
	Name    string `json:"name,omitempty"`
	Service string `json:"service,omitempty"`
}

// Pack is what is known of a release of several episodes. KeptEpisodes are the
// kept episodes of the searched season it has, by number; a pack whose content
// is unknown names none, whatever its name promises.
type Pack struct {
	Seasons      []int   `json:"seasons"`
	Contents     string  `json:"contents"`
	KeptEpisodes []int   `json:"keptEpisodes"`
	Accounts     []Place `json:"accounts"`
}

// SeasonCandidates is an episode's list from its season's last search.
type SeasonCandidates struct {
	Candidates
	Season int `json:"season,omitempty"`
	// Search is how the season's last search stands; the list can be of the
	// one before. NextSearchAt is when another may go out.
	Search       string    `json:"search,omitempty"`
	NextSearchAt time.Time `json:"nextSearchAt,omitzero"`
	// Withheld: the search answered, but not enough is known of this episode
	// to rank what it found.
	Withheld bool `json:"withheld,omitempty"`
}

// seasonRelease is a release of a season's search as it is stored, once.
type seasonRelease struct {
	storedCandidate        // Release is the release's own ID, before any episode's
	Indexer         string `json:"indexer,omitempty"`
	Private         bool   `json:"private,omitempty"`
}

// seasonReleases is the releases column.
type seasonReleases struct {
	Coverage       string          `json:"coverage,omitempty"`
	HeldIncomplete bool            `json:"heldIncomplete,omitempty"`
	Releases       []seasonRelease `json:"releases"`
}

// seasonRow is one release in an episode's order. Release is its ID as that
// episode's, which a pack has for each.
type seasonRow struct {
	Row     int             `json:"row"`
	Release string          `json:"release,omitempty"`
	Reason  core.KeepReason `json:"reason,omitempty"`
}

// seasonRanked is the ranked column. An empty column is no list.
type seasonRanked struct {
	Partial     bool        `json:"partial,omitempty"`
	Withheld    bool        `json:"withheld,omitempty"`
	NonTorrents int         `json:"nonTorrents,omitempty"`
	Omitted     int         `json:"omitted,omitempty"`
	Found       int         `json:"found"` // eligible rows, dropped ones included
	Eligible    []seasonRow `json:"eligible"`
	RuledOut    []seasonRow `json:"ruledOut"`
}

// seasonChoice is one entry of the choices column: the token of an eligible
// row and the file target of the release for that episode.
type seasonChoice struct {
	Token  string `json:"token"`
	Row    int    `json:"row"`
	Target string `json:"target,omitempty"`
}

// seasonKey names a season as its rows do.
type seasonKey struct {
	show   core.RatingKey
	season int
}

// seasonEpisode is a kept episode a season search is ranked for, with the
// state its list is judged by.
type seasonEpisode struct {
	keep     Keep
	revision int64 // the binding's
	title    *core.Title
	list     *seasonRanked // nil: nothing to store
	choices  []seasonChoice
}

// SeasonCandidates reads the episode's list from its season's last search. It
// searches nothing and asks no provider.
func (s Service) SeasonCandidates(ctx context.Context, p Principal, key core.RatingKey) (SeasonCandidates, error) {
	if !p.allows("sources.manage") {
		return SeasonCandidates{}, ErrForbidden
	}
	var out SeasonCandidates
	err := s.Store.snapshot(ctx, func(st *Store) error {
		if ok, err := st.applied(ctx, "keep", seasonStep); err != nil || !ok {
			return cmp.Or(err, ErrPending)
		}
		k, err := st.Find(ctx, key, ScopeTitle, AutoSlot)
		if err != nil {
			return err
		}
		out, err = st.seasonCandidates(ctx, k, key)
		return err
	})
	return out, err
}

// SearchSeason searches the season of the kept episode key, unless that was
// done within seasonRest, and returns the episode's list. One search serves
// every kept episode of the season.
func (s Service) SearchSeason(ctx context.Context, p Principal, key core.RatingKey) (SeasonCandidates, error) {
	if !p.allows("sources.manage") {
		return SeasonCandidates{}, ErrForbidden
	}
	if s.ReviewSeason == nil || s.Season == nil || s.Episodes == nil || s.CatalogTitle == nil {
		return SeasonCandidates{}, ErrSearchFailed
	}
	err := s.Store.snapshot(ctx, func(st *Store) error {
		if ok, err := st.applied(ctx, "keep", 22, seasonStep); err != nil || !ok {
			return cmp.Or(err, ErrPending)
		}
		if _, err := st.Find(ctx, key, ScopeTitle, AutoSlot); err != nil {
			return err
		}
		pinned, err := st.strictPin(ctx, key)
		return errors.Join(err, pinnedErr(pinned))
	})
	if err != nil {
		return SeasonCandidates{}, err
	}
	t, err := s.catalogued(ctx, key)
	if err != nil {
		return SeasonCandidates{}, err
	}
	number, ok := s.Season(t)
	if !ok {
		return SeasonCandidates{}, ErrNoSeason
	}
	now, err := s.Store.DatabaseTime(ctx)
	if err != nil {
		return SeasonCandidates{}, err
	}
	if t.IsFutureRelease(now) {
		return SeasonCandidates{}, ErrNotReleased
	}
	season := seasonKey{t.EpisodeShowKey(), number}
	if err := s.Store.reviews.join(ctx, fmt.Sprintf("season:%d:%d", season.show, season.season), func() error {
		work, done, ok := s.enter(context.Background())
		if !ok {
			return ErrClosing
		}
		defer done()
		return s.searchSeason(work, season, t)
	}); err != nil {
		return SeasonCandidates{}, err
	}
	return s.SeasonCandidates(ctx, p, key)
}

// searchSeason reserves the season, searches it once and stores the lists.
// pressed is the episode it was asked for.
func (s Service) searchSeason(work context.Context, season seasonKey, pressed *core.Title) error {
	ctx, stop := context.WithTimeout(work, seasonDeadline)
	defer stop()
	episodes, err := s.seasonEpisodes(ctx, season, pressed)
	if err != nil {
		return err
	}
	id := rand.Text()
	episodes, reserved, err := s.Store.reserveSeason(ctx, season, id, pressed.Key, episodes)
	if err != nil || !reserved {
		return err
	}
	end, _ := ctx.Deadline()
	rctx, stopReads := context.WithDeadline(ctx, end.Add(-reviewSave))
	defer stopReads()
	var held map[string][]Place
	complete := false
	var wg sync.WaitGroup
	if s.HeldOn != nil {
		wg.Go(func() {
			_ = guarded(func() error {
				held, complete = s.HeldOn(rctx)
				return nil
			})
		})
	}
	sctx, coverage := core.WithSearchCoverage(rctx)
	asks := make([]core.KeepSeasonEpisode, len(episodes))
	for i, e := range episodes {
		asks[i] = core.KeepSeasonEpisode{Title: e.title, Profile: e.keep.Profile}
	}
	var found []core.KeepSeasonReview
	err = guarded(func() error {
		var err error
		found, err = s.ReviewSeason(sctx, asks)
		return err
	})
	wg.Wait()
	if err == nil && len(found) != len(episodes) {
		err = errors.New("not every episode was ranked")
	}
	var releases seasonReleases
	if err == nil {
		releases, err = seasonLists(episodes, found, held, complete)
	}
	if err != nil {
		// What the search before it found stays.
		_ = s.Store.endSeason(ctx, season, id)
		return fmt.Errorf("%w: %v", ErrSearchFailed, err)
	}
	releases.Coverage = strings.Join(coverage.KeepCoverage(), ",")
	s.packContents(rctx, &releases, episodes)
	return s.Store.saveSeason(ctx, season, id, releases, episodes)
}

// seasonEpisodes are the kept episodes of the season that are out, pressed
// always among them. Beyond maxSeasonEpisodes the nearest to it are taken.
func (s Service) seasonEpisodes(ctx context.Context, season seasonKey, pressed *core.Title) ([]seasonEpisode, error) {
	keys, err := s.Episodes(ctx, season.show)
	if err != nil {
		return nil, fmt.Errorf("%w: catalogue: %v", ErrSearchFailed, err)
	}
	keys = slices.DeleteFunc(slices.Clone(keys), func(k core.RatingKey) bool {
		// An allocated key does not say its season; its title does, below.
		return k == pressed.Key || !k.Allocated() && k.Season() != season.season
	})
	keeps, err := s.Store.keptTitles(ctx, append(keys, pressed.Key))
	if err != nil {
		return nil, err
	}
	now, err := s.Store.DatabaseTime(ctx)
	if err != nil {
		return nil, err
	}
	var out []seasonEpisode
	for _, k := range keeps {
		t := pressed
		if k.TitleKey != pressed.Key {
			if t, err = s.catalogued(ctx, k.TitleKey); err != nil {
				continue // it has no list; the others do
			}
			if n, ok := s.Season(t); !ok || n != season.season || t.EpisodeShowKey() != season.show || t.IsFutureRelease(now) {
				continue
			}
		}
		out = append(out, seasonEpisode{keep: k, title: t})
	}
	if len(out) > maxSeasonEpisodes {
		away := func(e seasonEpisode) int {
			return max(e.title.Episode-pressed.Episode, pressed.Episode-e.title.Episode)
		}
		slices.SortStableFunc(out, func(a, b seasonEpisode) int { return cmp.Compare(away(a), away(b)) })
		out = out[:maxSeasonEpisodes]
	}
	// Titles are locked in this order.
	slices.SortFunc(out, func(a, b seasonEpisode) int { return cmp.Compare(a.keep.ID, b.keep.ID) })
	return out, nil
}

// packContents says of each pack which of the kept episodes it has: those its
// name lists, else those a stored file list proves. A name that says only the
// season proves none.
func (s Service) packContents(ctx context.Context, found *seasonReleases, episodes []seasonEpisode) {
	titles := make([]*core.Title, len(episodes))
	for i, e := range episodes {
		titles[i] = e.title
	}
	for i := range found.Releases {
		r := &found.Releases[i]
		if r.Pack == nil {
			continue
		}
		if r.Pack.Contents == PackUnknown && s.PackEpisodes != nil {
			has, known, err := s.PackEpisodes(ctx, core.Release{Name: r.Name, InfoHash: r.Content, Protocol: core.ProtocolTorrent}, titles)
			if err != nil || !known {
				continue
			}
			r.Pack.Contents = PackKnown
			for j, yes := range has {
				if yes {
					r.Pack.KeptEpisodes = append(r.Pack.KeptEpisodes, titles[j].Episode)
				}
			}
		}
		slices.Sort(r.Pack.KeptEpisodes)
		r.Pack.KeptEpisodes = slices.Compact(r.Pack.KeptEpisodes)
	}
}

// packOf describes a release of several episodes by its name; nil for any
// other. It has an episode of episodes that its name lists in one season.
func packOf(r core.Release, episodes []seasonEpisode, on []Place) *Pack {
	info := r.Info
	if !info.FullSeason && len(info.Episodes) < 2 && len(info.AbsoluteEpisodes) < 2 {
		return nil
	}
	p := &Pack{Seasons: append([]int{}, info.Seasons...), Contents: PackUnknown, KeptEpisodes: []int{}, Accounts: append([]Place{}, on...)}
	if len(info.Episodes) > 1 && len(info.Seasons) == 1 {
		p.Contents = PackNamed
		for _, e := range episodes {
			if e.title.Season == info.Seasons[0] && slices.Contains(info.Episodes, e.title.Episode) {
				p.KeptEpisodes = append(p.KeptEpisodes, e.title.Episode)
			}
		}
	}
	return p
}

// seasonLists gives every episode its list from its own review and returns the
// releases they name, each once. Rows are taken by rank across the episodes,
// so a season with more than fits loses the last rows of each, never one
// episode's whole list. It fails when no episode has a result.
func seasonLists(episodes []seasonEpisode, found []core.KeepSeasonReview, held map[string][]Place, complete bool) (seasonReleases, error) {
	out := seasonReleases{HeldIncomplete: !complete, Releases: []seasonRelease{}}
	answered, unanswered := false, false
	for i := range episodes {
		r := found[i]
		list := &seasonRanked{NonTorrents: r.NonTorrents, Omitted: r.Unlisted, Found: len(r.Eligible), Eligible: []seasonRow{}, RuledOut: []seasonRow{}}
		switch r.Verdict(r.Err) {
		case core.KeepReviewComplete:
			answered = true
		case core.KeepReviewPartial:
			answered, list.Partial = true, true
		case core.KeepReviewPinned:
			continue // the pin says so
		default:
			unanswered, list = true, &seasonRanked{Withheld: true}
		}
		episodes[i].list = list
	}
	if unanswered && !answered {
		return out, errors.New("the search has a result for no episode")
	}

	done := map[string]bool{}
	for hash, places := range held {
		done[hash] = slices.ContainsFunc(places, func(p Place) bool { return p.Finished })
	}
	index := map[string]int{}
	size := 0
	store := func(r core.Release) (int, bool) {
		if r.Target != nil && r.Target.PackID != "" {
			r.ID = r.Target.PackID
		}
		id := r.IndexerID + "\x00" + r.ID + "\x00" + r.TorrentInfoHash()
		if n, ok := index[id]; ok {
			out.Releases[n].Private = out.Releases[n].Private || r.Private
			return n, true
		}
		c := seasonRelease{storedCandidate: describe(r, done, complete), Indexer: r.IndexerID, Private: r.Private}
		c.Pack = packOf(r, episodes, held[c.Content])
		b, _ := json.Marshal(c)
		if len(out.Releases) >= maxSeasonReleases || size+len(b) > maxSeasonBytes {
			return 0, false
		}
		size += len(b) + 1
		index[id] = len(out.Releases)
		out.Releases = append(out.Releases, c)
		return index[id], true
	}
	sizes, full := make([]int, len(episodes)), make([]bool, len(episodes))
	each := func(most int, rows func(int) int, add func(i, n int) (int, bool)) {
		for n := range most {
			for i := range episodes {
				if l := episodes[i].list; l == nil || l.Withheld || full[i] || n >= rows(i) {
					continue
				}
				cost, ok := add(i, n)
				if sizes[i] += cost; !ok || sizes[i] > maxCandidateBytes {
					full[i] = true
				}
			}
		}
		for i := range episodes {
			full[i] = false
		}
	}
	each(maxEligible, func(i int) int { return len(found[i].Eligible) }, func(i, n int) (int, bool) {
		e, r := &episodes[i], found[i].Eligible[n]
		row, ok := store(r)
		if !ok {
			return 0, false
		}
		choice := seasonChoice{Token: rand.Text(), Row: len(e.list.Eligible)}
		if r.Target != nil {
			b, _ := json.Marshal(r.Target)
			choice.Target = string(b)
		}
		e.list.Eligible = append(e.list.Eligible, seasonRow{Row: row, Release: r.ID})
		// A release nobody could add has no token: no source, or no hash.
		if (Pick{Version: 1, Source: r.IndexerID, Release: r.ID, Content: r.InfoHash, Target: choice.Target}).usable() {
			e.choices = append(e.choices, choice)
		}
		return len(choice.Target) + 128, true
	})
	for i, r := range found {
		// Another episode's single is no release Keep ruled out for this one.
		found[i].RuledOut = slices.DeleteFunc(slices.Clone(r.RuledOut), func(o core.KeepRuledOut) bool {
			return o.Reason == core.KeepEpisodeMismatch && !o.Release.Info.FullSeason
		})
	}
	each(maxRuledOut, func(i int) int { return len(found[i].RuledOut) }, func(i, n int) (int, bool) {
		o := found[i].RuledOut[n]
		row, ok := store(o.Release)
		if ok {
			episodes[i].list.RuledOut = append(episodes[i].list.RuledOut, seasonRow{Row: row, Release: o.Release.ID, Reason: o.Reason.Known()})
		}
		return 96, ok
	})
	for i, e := range episodes {
		if e.list != nil && !e.list.Withheld {
			e.list.Omitted += len(found[i].Eligible) - len(e.list.Eligible) + len(found[i].RuledOut) - len(e.list.RuledOut)
		}
	}
	return out, nil
}

// keptTitles are the keeps of the given films and episodes themselves.
func (s *Store) keptTitles(ctx context.Context, keys []core.RatingKey) ([]Keep, error) {
	in, arg := store.IntegerKeyRows(store.DialectOf(s.pool), keys)
	var out []Keep
	err := s.each(ctx, `SELECT `+keepColumns+` FROM keep_titles WHERE scope='title' AND slot=? AND title_key IN (`+in+`) ORDER BY id`, func(rows *sql.Rows) error {
		k, err := scanKeep(rows)
		out = append(out, k)
		return err
	}, AutoSlot, arg)
	return out, err
}

// reserveSeason commits that search id of the season starts now, before
// anything is sent, and returns the episodes as they are kept at that moment.
// reserved is false within seasonRest of the last start, for an episode that
// was part of that search as it is kept now.
func (s *Store) reserveSeason(ctx context.Context, season seasonKey, id string, pressed core.RatingKey, episodes []seasonEpisode) (kept []seasonEpisode, reserved bool, err error) {
	err = s.tx(ctx, func(tx *sql.Tx) error {
		st := s.WithTx(tx)
		var asked *seasonEpisode
		for _, e := range episodes {
			switch now, err := st.lockEpisode(ctx, tx, e); {
			case errors.Is(err, ErrNotFound):
				continue
			case err != nil:
				return err
			default:
				kept = append(kept, now)
			}
		}
		for i := range kept {
			if kept[i].keep.TitleKey == pressed {
				asked = &kept[i]
			}
		}
		if asked == nil {
			return ErrNotFound
		}
		now, err := st.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		// The upsert locks the season's row, new or not.
		var started int64
		if err := tx.QueryRowContext(ctx, `INSERT INTO keep_season_searches(show_key,season,search_id,started_at,state) VALUES(?,?,'',0,?)
 ON CONFLICT(show_key,season) DO UPDATE SET season=excluded.season RETURNING started_at`, season.show, season.season, SeasonFailed).Scan(&started); err != nil {
			return err
		}
		if age := now.Sub(fromMS(started)); started != 0 && age >= 0 && age < seasonRest {
			var part bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_season_candidates WHERE keep_id=? AND title_key=? AND show_key=? AND season=? AND keep_revision=? AND binding_revision=? AND profile=?)`,
				asked.keep.ID, pressed, season.show, season.season, asked.keep.Revision, asked.revision, asked.keep.Profile).Scan(&part); err != nil || part {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE keep_season_searches SET search_id=?,started_at=?,state=? WHERE show_key=? AND season=?`, id, ms(now), SeasonSearching, season.show, season.season); err != nil {
			return err
		}
		// Each episode is part of the search from here. A list that still
		// says how its episode is kept stays until the search has another.
		for _, e := range kept {
			if _, err := tx.ExecContext(ctx, `INSERT INTO keep_season_candidates(keep_id,title_key,show_key,season,keep_revision,binding_revision,profile) VALUES(?,?,?,?,?,?,?)
 ON CONFLICT(keep_id,title_key) DO UPDATE SET show_key=excluded.show_key,season=excluded.season,keep_revision=excluded.keep_revision,binding_revision=excluded.binding_revision,profile=excluded.profile,ranked='',choices='[]'
 WHERE keep_season_candidates.show_key<>excluded.show_key OR keep_season_candidates.season<>excluded.season OR keep_season_candidates.keep_revision<>excluded.keep_revision
 OR keep_season_candidates.binding_revision<>excluded.binding_revision OR keep_season_candidates.profile<>excluded.profile`,
				e.keep.ID, e.keep.TitleKey, season.show, season.season, e.keep.Revision, e.revision, e.keep.Profile); err != nil {
				return err
			}
		}
		reserved = true
		return nil
	})
	return kept, reserved && err == nil, err
}

// pruneSeasons deletes the seasons nobody keeps a searched episode of any more:
// an episode's own row goes with its binding, the season's here. The row is
// read again once it is locked, so a search that starts meanwhile keeps it. The
// caller holds the leadership.
func (s *Store) pruneSeasons(ctx context.Context, now time.Time) error {
	if ok, err := s.applied(ctx, "keep", seasonStep); err != nil || !ok {
		return err
	}
	_, err := s.db.ExecContext(ctx, pruneSeasonsSQL, ms(now.Add(-candidateWindow)))
	return err
}

const pruneSeasonsSQL = `DELETE FROM keep_season_searches WHERE started_at<? AND NOT EXISTS(
 SELECT 1 FROM keep_season_candidates c WHERE c.show_key=keep_season_searches.show_key AND c.season=keep_season_searches.season)`

// lockEpisode locks e's keep and reads it and its binding as they are now;
// ErrNotFound when the episode is not kept any more.
func (s *Store) lockEpisode(ctx context.Context, tx *sql.Tx, e seasonEpisode) (seasonEpisode, error) {
	k, err := lockKeep(ctx, tx, e.keep.ID)
	if err != nil {
		return e, err
	}
	e.keep = k
	e.revision, err = s.bindingRevision(ctx, k.ID, k.TitleKey)
	return e, err
}

// endSeason marks search id as ended without a result.
func (s *Store) endSeason(ctx context.Context, season seasonKey, id string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE keep_season_searches SET state=? WHERE show_key=? AND season=? AND search_id=?`, SeasonFailed, season.show, season.season, id)
	return err
}

// saveSeason stores what search id found in place of the season's lists. An
// episode that was kept, bound or pinned otherwise meanwhile gets none, and a
// search that another one has replaced stores nothing.
func (s *Store) saveSeason(ctx context.Context, season seasonKey, id string, found seasonReleases, episodes []seasonEpisode) error {
	raw, err := json.Marshal(found)
	if err != nil {
		return err
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		st := s.WithTx(tx)
		var same []seasonEpisode
		for _, e := range episodes {
			now, err := st.lockEpisode(ctx, tx, e)
			if errors.Is(err, ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			pinned, err := st.strictPin(ctx, e.keep.TitleKey)
			if err != nil {
				return err
			}
			if e.list != nil && !pinned && now.keep.Revision == e.keep.Revision && now.keep.Profile == e.keep.Profile && now.revision == e.revision {
				same = append(same, e)
			}
		}
		at, err := st.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		if n, err := changedRows(tx.ExecContext(ctx, `UPDATE keep_season_searches SET state=?,listed_at=?,person_listed_at=?,releases=? WHERE show_key=? AND season=? AND search_id=?`,
			SeasonDone, ms(at), ms(at), string(raw), season.show, season.season, id)); err != nil || n == 0 {
			return err
		}
		// Every list names the releases just replaced.
		if _, err := tx.ExecContext(ctx, `UPDATE keep_season_candidates SET ranked='',choices='[]' WHERE show_key=? AND season=?`, season.show, season.season); err != nil {
			return err
		}
		for _, e := range same {
			ranked, err := json.Marshal(e.list)
			if err != nil {
				return err
			}
			choices, err := json.Marshal(append([]seasonChoice{}, e.choices...))
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE keep_season_candidates SET ranked=?,choices=? WHERE keep_id=? AND title_key=? AND show_key=? AND season=?`,
				string(ranked), string(choices), e.keep.ID, e.keep.TitleKey, season.show, season.season); err != nil {
				return err
			}
		}
		return nil
	})
}

// seasonRecord is an episode's row with its season's, as stored.
type seasonRecord struct {
	season   int
	state    string // of the last search, as it stands now
	started  time.Time
	stamp    candidateStamp
	binding  int64
	release  string // the binding's release, and its content
	content  string
	listed   bool
	releases seasonReleases
	ranked   seasonRanked
	choices  []seasonChoice
}

// seasonRecord reads the episode's part of its season's last search;
// ErrNotFound when it was never part of one.
func (s *Store) seasonRecord(ctx context.Context, k Keep, key core.RatingKey, now time.Time) (seasonRecord, error) {
	var r seasonRecord
	var started int64
	var releases, ranked, choices string
	err := s.db.QueryRowContext(ctx, `SELECT b.revision,b.release_id,COALESCE(h.content_key,''),c.season,c.keep_revision,c.binding_revision,c.profile,c.ranked,c.choices,q.state,q.started_at,q.listed_at,q.releases
 FROM keep_season_candidates c JOIN keep_bindings b ON b.keep_id=c.keep_id AND b.title_key=c.title_key LEFT JOIN keep_holds h ON h.id=b.hold_id
 JOIN keep_season_searches q ON q.show_key=c.show_key AND q.season=c.season WHERE c.keep_id=? AND c.title_key=?`, k.ID, key).Scan(
		&r.binding, &r.release, &r.content, &r.season, &r.stamp.keepRevision, &r.stamp.bindingRevision, &r.stamp.profile, &ranked, &choices, &r.state, &started, &r.stamp.checked, &releases)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	if err != nil {
		return r, err
	}
	r.started = fromMS(started)
	if age := now.Sub(r.started); r.state == SeasonSearching && (age < 0 || age >= seasonDeadline) {
		r.state = SeasonFailed // its node stopped before it could say so
	}
	if r.listed = ranked != "" && releases != ""; !r.listed {
		return r, nil
	}
	return r, errors.Join(json.Unmarshal([]byte(releases), &r.releases), json.Unmarshal([]byte(ranked), &r.ranked), json.Unmarshal([]byte(choices), &r.choices))
}

// row is the display of one row of the list.
func (r seasonRecord) row(e seasonRow) Candidate {
	if e.Row < 0 || e.Row >= len(r.releases.Releases) {
		return Candidate{Name: HiddenName, NameHidden: true, Held: HeldUnknown}
	}
	stored := r.releases.Releases[e.Row]
	c := safeCandidate(stored.Candidate)
	c.Current = r.content != "" && e.Release == r.release && stored.Content == r.content
	return c
}

// seasonCandidates reads the list of one episode with the binding it is
// judged against.
func (s *Store) seasonCandidates(ctx context.Context, k Keep, key core.RatingKey) (SeasonCandidates, error) {
	out := SeasonCandidates{Candidates: Candidates{State: CandidatesNone, Eligible: []Candidate{}, RuledOut: []Candidate{}}}
	var err error
	if out.Pinned, err = s.strictPin(ctx, key); err != nil {
		return out, err
	}
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return out, err
	}
	r, err := s.seasonRecord(ctx, k, key, now)
	if errors.Is(err, ErrNotFound) {
		return out, nil
	}
	if err != nil {
		return SeasonCandidates{}, err
	}
	out.Season, out.Search, out.NextSearchAt = r.season, r.state, r.started.Add(seasonRest)
	if !r.listed {
		return out, nil
	}
	out.SearchedAt, out.Profile = fromMS(r.stamp.checked.Int64), r.stamp.profile.String
	if out.Withheld = r.ranked.Withheld; out.Withheld {
		return out, nil
	}
	out.PickableUntil = out.SearchedAt.Add(candidateWindow)
	out.Partial, out.Coverage, out.HeldIncomplete = r.ranked.Partial, r.releases.Coverage, r.releases.HeldIncomplete
	out.NonTorrents, out.Omitted = r.ranked.NonTorrents, r.ranked.Omitted
	out.State = candidateState(k, r.binding, r.stamp, now)
	tokens := map[int]string{}
	if out.State == CandidatesReady {
		for _, c := range r.choices {
			tokens[c.Row] = c.Token
		}
	}
	for i, e := range r.ranked.Eligible {
		c := r.row(e)
		c.Rank, c.Token = i+1, tokens[i]
		out.Eligible = append(out.Eligible, c)
	}
	for i, e := range r.ranked.RuledOut {
		c := r.row(e)
		c.Rank, c.Reason = r.ranked.Found+i+1, e.Reason.Known()
		out.RuledOut = append(out.RuledOut, c)
	}
	return out, nil
}

// seasonChoice is choiceFor for the episode's list from its season.
func (s *Store) seasonChoice(ctx context.Context, k Keep, key core.RatingKey, token string) (Choice, Candidate, error) {
	if ok, err := s.applied(ctx, "keep", seasonStep); err != nil || !ok {
		return Choice{}, Candidate{}, cmp.Or(err, ErrChoiceStale)
	}
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return Choice{}, Candidate{}, err
	}
	r, err := s.seasonRecord(ctx, k, key, now)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return Choice{}, Candidate{}, err
	}
	if err != nil || !r.listed || candidateState(k, r.binding, r.stamp, now) != CandidatesReady {
		return Choice{}, Candidate{}, ErrChoiceStale
	}
	for _, c := range r.choices {
		if c.Token != token || c.Row < 0 || c.Row >= len(r.ranked.Eligible) {
			continue
		}
		e := r.ranked.Eligible[c.Row]
		if e.Row < 0 || e.Row >= len(r.releases.Releases) {
			break
		}
		stored := r.releases.Releases[e.Row]
		return Choice{Version: 1, Source: stored.Indexer, Release: e.Release, Content: stored.Content, Target: c.Target, Private: stored.Private, Season: true}, r.row(e), nil
	}
	return Choice{}, Candidate{}, ErrChoiceStale
}
