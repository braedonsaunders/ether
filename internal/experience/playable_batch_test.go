package experience

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
)

// countingLibraries is one catalogue filter library whose membership is a
// real indexed query, the way a filtered library runs on both SQLite and
// PostgreSQL. It records whether the service used the single-key or the
// set-based entry point.
type countingLibraries struct {
	fakePluginLibraries
	db     *sql.DB
	libs   []core.Library
	deny   map[core.RatingKey]bool
	single int
	batch  int
}

func (c *countingLibraries) Libraries(context.Context) ([]core.Library, error) { return c.libs, nil }
func (c *countingLibraries) Library(_ context.Context, id core.LibraryID) (core.Library, error) {
	return core.Library{}, core.ErrNotFound
}

// membership runs one real SQL round trip over the test database so
// store.WithQueryStats sees the cost on whichever driver the test uses.
func (c *countingLibraries) membership(ctx context.Context, keys []core.RatingKey) error {
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(keys)), ",")
	args := make([]any, len(keys))
	for i := range keys {
		args[i] = int64(keys[i]) & 0x7fffffff
	}
	var n int
	return c.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM favorites_items WHERE viewer_id IN (`+placeholders+`)`, args...).Scan(&n)
}

func (c *countingLibraries) MemberOf(ctx context.Context, _ core.Library, key core.RatingKey) (bool, error) {
	c.single++
	if err := c.membership(ctx, []core.RatingKey{key}); err != nil {
		return false, err
	}
	return !c.deny[key], nil
}

func (c *countingLibraries) MembersOf(ctx context.Context, _ core.Library, keys []core.RatingKey) (map[core.RatingKey]bool, error) {
	c.batch++
	if len(keys) == 0 {
		return map[core.RatingKey]bool{}, nil
	}
	if err := c.membership(ctx, keys); err != nil {
		return nil, err
	}
	out := make(map[core.RatingKey]bool, len(keys))
	for _, k := range keys {
		if !c.deny[k] {
			out[k] = true
		}
	}
	return out, nil
}

// watchPhaseState records the query and write counters when the watch state
// write begins, separating authorization reads from the per-episode writes.
type watchPhaseState struct {
	*state.State
	stats      *store.QueryStats
	startedAt  time.Time
	queries    int64
	writes     int64
	writeCalls int
	writeKeys  int
}

func (w *watchPhaseState) ScrobbleMany(ctx context.Context, userID int64, keys []core.RatingKey) error {
	w.startedAt = time.Now()
	w.queries = w.stats.Queries()
	w.writes = w.stats.Writes()
	w.writeCalls++
	w.writeKeys = len(keys)
	return w.State.ScrobbleMany(ctx, userID, keys)
}

type markOpts struct {
	episodes    int  // episodes of the marked show/season
	season      bool // mark the season instead of the show
	foreign     int  // episodes of a second show (ShowKey 43)
	denyForeign bool // second show is outside the viewer's filter library
}

type markResult struct {
	err          error
	totalQueries int64
	authQueries  int64
	totalWrites  int64
	authWrites   int64
	single       int
	batch        int
	parentCalls  int
	parentKeys   int
	getTitle     int
	watched      int
	episodes     int
	authElapsed  time.Duration
	totalElapsed time.Duration
	baseQueries  int64
	baseElapsed  time.Duration
	baseSingle   int
	baseBatch    int
	baseErr      error
}

// runMark marks a show or season watched through the real experience
// service, state store and test database, measuring the authorization phase
// between episode expansion and the watch write.
func runMark(t *testing.T, opts markOpts) markResult {
	t.Helper()
	ctx := context.Background()
	db := store.OpenTest(t)
	watch := state.New(db, state.Options{})
	t.Cleanup(func() { _ = watch.Close(context.Background()) })
	viewer := &core.User{ID: 1, IsOwner: true}

	show := core.Title{Key: core.ShowKey(42), Type: core.TypeShow, Title: "Show"}
	seasonTitle := core.Title{Key: core.SeasonKey(42, 1), Type: core.TypeSeason, ShowKey: show.Key, Season: 1, Title: "Season 1"}
	other := core.Title{Key: core.ShowKey(43), Type: core.TypeShow, Title: "Other Show"}

	episodes := make([]core.Title, 0, opts.episodes+opts.foreign)
	for i := 0; i < opts.episodes; i++ {
		episodes = append(episodes, core.Title{
			Key: core.EpisodeKey(42, 1, i+1), Type: core.TypeEpisode, ShowKey: show.Key, Season: 1, Episode: i + 1, Title: "Episode",
		})
	}
	for i := 0; i < opts.foreign; i++ {
		episodes = append(episodes, core.Title{
			Key: core.EpisodeKey(43, 1, i+1), Type: core.TypeEpisode, ShowKey: other.Key, Season: 1, Episode: i + 1, Title: "Foreign Episode",
		})
	}
	titles := map[core.RatingKey]*core.Title{
		show.Key:        &show,
		seasonTitle.Key: &seasonTitle,
		other.Key:       &other,
	}
	for i := range episodes {
		titles[episodes[i].Key] = &episodes[i]
	}

	deny := map[core.RatingKey]bool{}
	if opts.denyForeign {
		deny[other.Key] = true
	}
	libs := &countingLibraries{
		db:   db,
		deny: deny,
		libs: []core.Library{{ID: 9, Name: "Shows", Source: core.LibraryCatalog, MediaType: core.TypeShow,
			Rules: []core.LibraryExclusion{{Name: "pick"}}}},
	}

	measured, stats := store.WithQueryStats(ctx)
	phase := &watchPhaseState{State: watch, stats: stats}

	var (
		queriesAtExpand int64
		writesAtExpand  int64
		expandAt        time.Time
		parentCalls     int
		parentKeys      int
		getTitleCalls   int
	)
	probe := func(ctx context.Context, keys []core.RatingKey) error {
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(keys)), ",")
		args := make([]any, len(keys))
		for i := range keys {
			args[i] = int64(keys[i]) & 0x7fffffff
		}
		var n int
		return db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM favorites_items WHERE viewer_id IN (`+placeholders+`)`, args...).Scan(&n)
	}
	expand := func() []core.Title {
		// Episode authorization begins after the container itself was authorized.
		libs.single, libs.batch = 0, 0
		parentCalls, parentKeys, getTitleCalls = 0, 0, 0
		queriesAtExpand = stats.Queries()
		writesAtExpand = stats.Writes()
		expandAt = time.Now()
		return episodes
	}

	s := &Service{d: ServiceDeps{
		Active:          func(context.Context, int64) (*core.User, error) { return viewer, nil },
		Protocol:        "vela",
		PluginLibraries: libs,
		Get: func(_ context.Context, _ *core.User, key core.RatingKey) (*core.Title, error) {
			title, ok := titles[key]
			if !ok {
				return nil, core.ErrNotFound
			}
			return title, nil
		},
		CachedGet: func(_ context.Context, key core.RatingKey) (*core.Title, error) {
			title, ok := titles[key]
			if !ok {
				return nil, core.ErrNotFound
			}
			return title, nil
		},
		ParentTitles: func(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
			parentCalls++
			parentKeys += len(keys)
			if err := probe(ctx, keys); err != nil {
				return nil, err
			}
			out := make(map[core.RatingKey]core.Title, len(keys))
			for _, key := range keys {
				if title, ok := titles[key]; ok {
					out[key] = *title
				}
			}
			return out, nil
		},
		Grandchildren: func(context.Context, *core.User, core.RatingKey) ([]core.Title, error) {
			return expand(), nil
		},
		Children: func(context.Context, *core.User, core.RatingKey) ([]core.Title, error) {
			return expand(), nil
		},
		Visibility: Visibility{
			SectionFor: func(core.MediaType) (int, bool) { return 1, true },
			GetTitle: func(ctx context.Context, key core.RatingKey) (*core.Title, error) {
				getTitleCalls++
				if err := probe(ctx, []core.RatingKey{key}); err != nil {
					return nil, err
				}
				title, ok := titles[key]
				if !ok {
					return nil, core.ErrNotFound
				}
				return title, nil
			},
		},
		LibraryPresentation: func(_ core.Presentations, mt core.MediaType) (core.MediaType, string, bool) {
			return mt, "shows", true
		},
		State: phase,
	}}

	// Before: the per-title authorization loop setPlayed used to run, one
	// s.playable call per episode on the same fixture and database.
	baseCtx, baseStats := store.WithQueryStats(context.Background())
	baseStart := time.Now()
	var baseErr error
	libs.single, libs.batch = 0, 0
	for i := range episodes {
		if _, baseErr = s.playable(baseCtx, viewer, episodes[i].Key); baseErr != nil {
			break
		}
	}
	baseElapsed := time.Since(baseStart)
	baseQueries := baseStats.Queries()
	baseSingle, baseBatch := libs.single, libs.batch

	key := show.Key
	if opts.season {
		key = seasonTitle.Key
	}
	libs.single, libs.batch = 0, 0
	start := time.Now()
	err := s.SetPlayed(measured, viewer, key)
	totalElapsed := time.Since(start)
	totalQueries := stats.Queries()
	totalWrites := stats.Writes()

	result := markResult{
		err:          err,
		totalQueries: totalQueries,
		totalWrites:  totalWrites,
		single:       libs.single,
		batch:        libs.batch,
		parentCalls:  parentCalls,
		parentKeys:   parentKeys,
		getTitle:     getTitleCalls,
		episodes:     len(episodes),
		totalElapsed: totalElapsed,
		baseQueries:  baseQueries,
		baseElapsed:  baseElapsed,
		baseSingle:   baseSingle,
		baseBatch:    baseBatch,
		baseErr:      baseErr,
	}
	if !expandAt.IsZero() {
		if phase.writeCalls > 0 {
			result.authQueries = phase.queries - queriesAtExpand
			result.authWrites = phase.writes - writesAtExpand
			result.authElapsed = phase.startedAt.Sub(expandAt)
		} else {
			// Refused during authorization: no write phase started.
			result.authQueries = stats.Queries() - queriesAtExpand
			result.authWrites = stats.Writes() - writesAtExpand
			result.authElapsed = time.Since(expandAt)
		}
	}
	for i := range episodes {
		status, gerr := watch.Get(ctx, viewer.ID, episodes[i].Key)
		if gerr == nil && status.ViewCount > 0 {
			result.watched++
		}
	}
	kind := "show"
	if opts.season {
		kind = "season"
	}
	t.Logf("mark %s episodes=%d (foreign=%d deny=%v): before per-title auth queries=%d in %v (single=%d batch=%d err=%v); after auth queries=%d writes=%d in %v; total queries=%d writes=%d in %v; membership single=%d batch=%d; parent reads=%d (keys=%d); GetTitle=%d; watched=%d; err=%v",
		kind, opts.episodes, opts.foreign, opts.denyForeign,
		result.baseQueries, result.baseElapsed, result.baseSingle, result.baseBatch, result.baseErr,
		result.authQueries, result.authWrites, result.authElapsed,
		result.totalQueries, result.totalWrites, result.totalElapsed,
		result.single, result.batch, result.parentCalls, result.parentKeys,
		result.getTitle, result.watched, result.err)
	return result
}

// Mark-watched on a show or season authorizes every episode with one
// set-based membership query per filter library and one batched parent read,
// never one lookup per episode.
func TestSetPlayedBatchesEpisodeAuthorization(t *testing.T) {
	for _, tc := range []struct {
		name   string
		season bool
	}{
		{"show", false},
		{"season", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := runMark(t, markOpts{episodes: 120, season: tc.season})
			if r.err != nil {
				t.Fatalf("SetPlayed: %v", r.err)
			}
			if r.watched != 120 {
				t.Fatalf("watched %d episodes, want 120", r.watched)
			}
			if r.single != 0 || r.batch != 1 {
				t.Fatalf("episode membership lookups: single=%d batch=%d, want 0 and 1", r.single, r.batch)
			}
			if r.parentCalls != 1 || r.parentKeys != 1 {
				t.Fatalf("parent reads: calls=%d keys=%d, want one batched read of the show", r.parentCalls, r.parentKeys)
			}
			if r.getTitle != 0 {
				t.Fatalf("per-episode GetTitle policy reads=%d, want 0", r.getTitle)
			}
			if r.baseErr != nil {
				t.Fatalf("per-title baseline: %v", r.baseErr)
			}
			if r.baseQueries < int64(r.episodes) || r.baseSingle != 120 {
				t.Fatalf("baseline did not measure per-episode authorization: queries=%d single=%d", r.baseQueries, r.baseSingle)
			}
			if r.authQueries >= r.baseQueries {
				t.Fatalf("batched authorization queries=%d did not improve on per-title=%d", r.authQueries, r.baseQueries)
			}
			// Authorization cost is a small constant, independent of episodes.
			if r.authQueries > 12 {
				t.Fatalf("episode authorization ran %d queries for %d episodes; want a constant bound", r.authQueries, 120)
			}
		})
	}
}

// Authorization queries for a show mark do not grow with the episode count.
func TestSetPlayedAuthorizationDoesNotGrowWithEpisodes(t *testing.T) {
	small := runMark(t, markOpts{episodes: 10})
	large := runMark(t, markOpts{episodes: 80})
	if small.err != nil || large.err != nil {
		t.Fatalf("SetPlayed: small=%v large=%v", small.err, large.err)
	}
	if small.watched != 10 || large.watched != 80 {
		t.Fatalf("watched small=%d large=%d, want 10 and 80", small.watched, large.watched)
	}
	if small.authQueries != large.authQueries {
		t.Fatalf("authorization queries grew with episodes: 10 episodes=%d, 80 episodes=%d",
			small.authQueries, large.authQueries)
	}
}

// An episode whose show is outside the viewer's filter libraries is still
// refused, and a refused mark writes nothing even when other episodes are
// allowed, matching the per-title authorization it replaces.
func TestSetPlayedRefusesEpisodeOutsideViewerLibraries(t *testing.T) {
	refused := runMark(t, markOpts{episodes: 4, foreign: 2, denyForeign: true})
	if !errors.Is(refused.err, core.ErrNotFound) {
		t.Fatalf("SetPlayed error = %v, want ErrNotFound for an episode outside the viewer's libraries", refused.err)
	}
	if refused.watched != 0 {
		t.Fatalf("refused mark watched %d episodes, want no partial writes", refused.watched)
	}

	allowed := runMark(t, markOpts{episodes: 4, foreign: 2})
	if allowed.err != nil {
		t.Fatalf("SetPlayed with every episode in the viewer's libraries: %v", allowed.err)
	}
	if allowed.watched != 6 {
		t.Fatalf("watched %d episodes, want 6", allowed.watched)
	}
}
