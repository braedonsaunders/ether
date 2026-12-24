package calendar

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/store"
)

// The dates of the window find what is kept: films by either date, a show by an episode
// with a date of its own or an announced season, and a show of which somebody keeps an
// episode by that. A day that is only guessed finds nothing.
func TestKeptTitlesOfAWindow(t *testing.T) {
	db, ctx := store.OpenTest(t), t.Context()
	s := keep.NewStore(db, time.Now)
	owner := keep.Reason{Reason: keep.ReasonOwner, Source: "1"}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	add := func(k keep.Keep) keep.Keep {
		t.Helper()
		k, err := s.Add(ctx, k, owner)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	catalogued := func(key core.RatingKey, kind string, show core.RatingKey, season int, at time.Time) {
		t.Helper()
		exec(`INSERT INTO catalog_titles(key,type,title,show_key,season,released_ts) VALUES(?,?,'x',?,?,?)`, key, kind, show, season, at.Unix())
	}
	from := time.Date(2030, 3, 4, 0, 0, 0, 0, time.UTC)
	until, in := from.AddDate(0, 0, 42), from.AddDate(0, 0, 10)
	expect := func(name string, shows, films []core.RatingKey) {
		t.Helper()
		got, err := s.CalendarTitles(ctx, from, until)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got.Shows, shows) || !slices.Equal(got.Films, films) {
			t.Errorf("%s: %v and %v, want %v and %v", name, got.Shows, got.Films, shows, films)
		}
	}
	if got, err := s.CalendarTitles(ctx, from, until); err != nil || got.Any {
		t.Fatalf("nothing is kept: %+v %v", got, err)
	}

	mine := []core.RatingKey{core.ShowKey(9)}
	show := add(keep.Keep{TitleKey: mine[0], Scope: keep.ScopeShow})
	exec(`INSERT INTO keep_members(show_id,title_key,season,episode) VALUES(?,?,1,1)`, show.ID, core.EpisodeKey(9, 1, 1))
	expect("without a date", nil, nil)
	exec(`UPDATE keep_members SET airs_at=?,dated=0`, in.UnixMilli())
	expect("a day that is only guessed", nil, nil)
	for name, tc := range map[string]struct {
		at    time.Time
		shows []core.RatingKey
	}{"first day": {from, mine}, "last day": {until.Add(-time.Second), mine}, "the day after": {until, nil},
		"playable days before its date": {from.AddDate(0, 0, -3), mine}, "long before": {from.AddDate(0, 0, -20), nil}} {
		exec(`UPDATE keep_members SET airs_at=?,dated=1`, tc.at.UnixMilli())
		expect(name, tc.shows, nil)
	}
	exec(`UPDATE keep_members SET airs_at=0,dated=0`)
	catalogued(core.SeasonKey(9, 2), "season", mine[0], 2, in)
	catalogued(core.SeasonKey(10, 2), "season", core.ShowKey(10), 2, in) // nobody keeps it
	expect("an announced season", mine, nil)
	exec(`DELETE FROM catalog_titles`)
	exec(`INSERT INTO catalog_order_seasons(show_key,provider,order_kind,season,season_key,title,summary,poster,air_date,episode_count) VALUES(?,'tvdb','dvd',2,?,'','','','2030-03-20',0)`, mine[0], core.SeasonKey(9, 2))
	expect("one of another order", mine, nil)
	exec(`DELETE FROM catalog_order_seasons`)

	// Episodes of shows that nobody keeps; the last one nobody keeps either.
	past := from.AddDate(-1, 0, 0)
	for n, at := range map[int64]time.Time{21: in, 22: past, 23: past, 24: in} {
		catalogued(core.EpisodeKey(n, 1, 1), "episode", core.ShowKey(n), 1, at)
		if n < 24 {
			add(keep.Keep{TitleKey: core.EpisodeKey(n, 1, 1)})
		}
	}
	exec(`INSERT INTO catalog_episode_provider_air(key,air_ts) VALUES(?,?)`, core.EpisodeKey(22, 1, 1), in.Unix())
	exec(`INSERT INTO catalog_order_episodes(show_key,provider,order_kind,season,episode,episode_key,absolute,air_date) VALUES(?,'tvdb','dvd',1,1,?,1,'2030-03-20')`, core.ShowKey(23), core.EpisodeKey(23, 1, 1))
	expect("episodes kept by themselves", []core.RatingKey{core.ShowKey(21), core.ShowKey(22), core.ShowKey(23)}, nil)
	exec(`DELETE FROM keep_titles WHERE scope='title'`)

	old, soon, later := from.AddDate(-3, 0, 0), from.AddDate(0, -2, 0), until.AddDate(0, 1, 0)
	var films []core.RatingKey
	for i, f := range []struct {
		cinema, home, disc time.Time
		found              bool
	}{
		{in, time.Time{}, time.Time{}, true},
		{old, in, in, true},
		{in, later, later, true},
		{old, old, old, false},
		{old, soon, in, true}, // on television first
		{old, soon, old, false},
	} {
		key := core.MovieKey(int64(100 + i))
		catalogued(key, "movie", 0, 0, f.cinema)
		if !f.home.IsZero() {
			exec(`INSERT INTO catalog_home_release(key,checked,earliest_ts) VALUES(?,1,?)`, key, f.home.Unix())
			exec(`INSERT INTO catalog_home_release_dates(key,country,kind,released_ts) VALUES(?,'US',5,?)`, key, f.disc.Unix())
		}
		add(keep.Keep{TitleKey: key})
		if f.found {
			films = append(films, key)
		}
	}
	catalogued(core.MovieKey(200), "movie", 0, 0, in) // nobody keeps it
	expect("films", nil, films)

	exec(`UPDATE keep_members SET airs_at=?,dated=1`, in.UnixMilli())
	expect("with the show", mine, films)
	exec(`UPDATE keep_reasons SET reason='left'`)
	expect("all of it left its lists", nil, nil)
	if got, err := s.CalendarTitles(ctx, from, until); err != nil || got.Any {
		t.Errorf("nobody wants anything: %+v %v", got, err)
	}
}

// loadDatedCatalogue writes a film, a season and an episode for each of the first 8,000
// days, in every place that dates one, and keeps 20,000 films, 500 shows and 500
// episodes: every 40th.
func loadDatedCatalogue(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := t.Context()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	date := `date(i*86400,'unixepoch')`
	if store.DialectOf(db) == store.Postgres {
		date = `to_char(DATE '1970-01-01'+CAST(i AS INTEGER),'YYYY-MM-DD')`
		// The catalogue's tallies, kept by a trigger for each row, are not read here.
		exec(`SET LOCAL session_replication_role = replica`)
	}
	days := func(n int) string {
		return fmt.Sprintf("WITH RECURSIVE n(i) AS (SELECT CAST(1 AS BIGINT) UNION ALL SELECT i+1 FROM n WHERE i<%d) ", n)
	}
	movie := fmt.Sprintf("%d+i", int64(core.MovieKey(0)))
	show := fmt.Sprintf("%d+i", int64(core.ShowKey(0)))
	season := fmt.Sprintf("%d+i*10000+1", int64(core.SeasonKey(0, 0)))
	episode := fmt.Sprintf("%d+i*10000000+10001", int64(core.EpisodeKey(0, 0, 0)))
	exec(days(8000) + `INSERT INTO catalog_titles(key,type,title,released_ts) SELECT ` + movie + `,'movie','x',i*86400 FROM n`)
	exec(days(8000) + `INSERT INTO catalog_titles(key,type,title,show_key,season,released_ts) SELECT ` + season + `,'season','x',` + show + `,1,i*86400 FROM n`)
	exec(days(8000) + `INSERT INTO catalog_titles(key,type,title,show_key,season,episode,released_ts) SELECT ` + episode + `,'episode','x',` + show + `,1,1,i*86400 FROM n`)
	exec(days(8000) + `INSERT INTO catalog_home_release(key,checked,earliest_ts) SELECT ` + movie + `,1,i*86400 FROM n`)
	exec(days(8000) + `INSERT INTO catalog_home_release_dates(key,country,kind,released_ts) SELECT ` + movie + `,'US',4,i*86400 FROM n`)
	exec(days(8000) + `INSERT INTO catalog_episode_provider_air(key,air_ts) SELECT ` + episode + `,i*86400 FROM n`)
	exec(days(8000) + `INSERT INTO catalog_order_seasons(show_key,provider,order_kind,season,season_key,title,summary,poster,air_date,episode_count) SELECT ` + show + `,'tvdb','dvd',1,` + season + `,'','','',` + date + `,1 FROM n`)
	exec(days(8000) + `INSERT INTO catalog_order_episodes(show_key,provider,order_kind,season,episode,episode_key,absolute,air_date) SELECT ` + show + `,'tvdb','dvd',1,1,` + episode + `,1,` + date + ` FROM n`)
	exec(days(20000) + `INSERT INTO keep_titles(title_key,created_at,updated_at) SELECT ` + movie + `,0,0 FROM n`)
	exec(days(20000) + `INSERT INTO keep_titles(title_key,scope,created_at,updated_at) SELECT ` + show + `,'show',0,0 FROM n WHERE i%40=0`)
	exec(days(20000) + `INSERT INTO keep_titles(title_key,created_at,updated_at) SELECT ` + episode + `,0,0 FROM n WHERE i%40=0`)
	exec(`INSERT INTO keep_reasons(keep_id,reason,created_at) SELECT id,'owner',0 FROM keep_titles`)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// Every question goes from its dates to what is kept, by an index: neither how much is
// kept outside the window nor how much is catalogued there costs anything. SQLite also
// does with statistics from before there was anything.
func TestKeptTitlesPlans(t *testing.T) {
	db, ctx := store.OpenTest(t), t.Context()
	analyze := func() {
		t.Helper()
		if _, err := db.ExecContext(ctx, `ANALYZE`); err != nil {
			t.Fatal(err)
		}
	}
	analyze()
	loadDatedCatalogue(t, db)
	from := time.Unix(1000*86400, 0).UTC()
	until := from.AddDate(0, 0, 42)
	for _, fresh := range []bool{false, true} {
		if fresh {
			analyze()
		}
		request, stats := store.WithQueryStats(ctx)
		got, err := keep.NewStore(db, time.Now).CalendarTitles(request, from, until)
		if err != nil || len(got.Films) != 42 || !slices.Equal(got.Shows, []core.RatingKey{core.ShowKey(1000), core.ShowKey(1040)}) {
			t.Fatalf("%d films, shows %v, %v", len(got.Films), got.Shows, err)
		}
		seen := 0
		for _, stmt := range stats.Statements() {
			var args []any
			switch {
			case strings.Contains(stmt.SQL, "h.earliest_ts"):
				args = []any{from.AddDate(-1, 0, 0).Unix(), until.Unix(), from.Unix(), from.Unix(), until.Unix()}
			case strings.Contains(stmt.SQL, "p.air_date"):
				args = []any{from.Format(time.DateOnly), until.Format(time.DateOnly)}
			case strings.Contains(stmt.SQL, "t.released_ts"), strings.Contains(stmt.SQL, "p.air_ts"):
				args = []any{from.Unix(), until.Unix()}
			default:
				continue
			}
			seen++
			if fresh || store.DialectOf(db) == store.SQLite {
				t.Run(fmt.Sprintf("%d, statistics %v", seen, fresh), func(t *testing.T) { checkCalendarDatePlan(t, db, stmt.SQL, args...) })
			}
		}
		if seen != 7 {
			t.Fatalf("saw %d questions by date, want 7", seen)
		}
	}
}

type fakeKept struct {
	titles KeptTitles
	words  map[core.RatingKey]string
	asked  []KeptEntry
}

func (f *fakeKept) Titles(context.Context, time.Time, time.Time) (KeptTitles, error) {
	return f.titles, nil
}

func (f *fakeKept) Words(_ context.Context, entries []KeptEntry) (map[core.RatingKey]string, error) {
	f.asked = entries
	return maps.Clone(f.words), nil
}

// keptFixture is the household's calendar with Keep on, and what it had without.
func keptFixture(t *testing.T) (*fixture, *fakeKept, map[string]Entry) {
	t.Helper()
	f := newFixture(t)
	before := byTitle(f.get(t, Query{}))
	k := &fakeKept{words: map[core.RatingKey]string{}, titles: KeptTitles{Any: true, Films: map[core.RatingKey]KeptDate{}}}
	f.svc.o.Kept = func(context.Context) Kept { return k }
	return f, k, before
}

// How a title is kept is its own fact beside whether it can be played: an episode can
// be played and be missing. It is read for each answer, and the calendar in the cache
// is not changed by it.
func TestKeptWordsAreReadForEachAnswer(t *testing.T) {
	f, k, _ := keptFixture(t)
	k.titles.Shows = []core.RatingKey{showA}
	aired, premiere := core.EpisodeKey(100, 2, 1), core.SeasonKey(100, 3)
	k.words[aired], k.words[premiere] = "missing", "unreleased"
	got := byTitle(f.get(t, Query{}))
	if e := got["Night Desk 2x1"]; e.State != StateAvailable || e.Kept != "missing" || !slices.Equal(e.Reasons, []string{ReasonWatching, ReasonKept}) || !slices.Equal(e.Viewers, []int64{1, 2}) {
		t.Errorf("playable and missing: %+v", e)
	}
	if e := got["Night Desk 3x0"]; e.Kept != "unreleased" {
		t.Errorf("an announced season: %+v", e)
	}
	// One its show does not want is only for who watches it.
	if e := got["Night Desk 2x3"]; e.Kept != "" || !slices.Equal(e.Reasons, []string{ReasonWatching}) || !slices.Equal(e.Viewers, []int64{1}) {
		t.Errorf("not wanted: %+v", e)
	}
	asked := map[core.RatingKey]KeptEntry{}
	for _, e := range k.asked {
		asked[e.Key] = e
	}
	if e := asked[aired]; e.Show != showA || e.Season != 2 || e.Episode == nil || e.Episode.Episode != 1 || asked[core.MovieKey(1)] != (KeptEntry{Key: core.MovieKey(1)}) {
		t.Errorf("asked %+v", k.asked)
	}

	k.words[aired] = "here"
	calls := f.cat.calls
	if e := byTitle(f.get(t, Query{}))["Night Desk 2x1"]; e.Kept != "here" {
		t.Errorf("after it came: %+v", e)
	}
	delete(k.words, aired)
	if e := byTitle(f.get(t, Query{}))["Night Desk 2x1"]; e.Kept != "" || slices.Contains(e.Reasons, ReasonKept) || !slices.Equal(e.Viewers, []int64{1}) {
		t.Errorf("not kept any more: %+v", e)
	}
	k.words[aired] = "coming"
	if e := byTitle(f.get(t, Query{}))["Night Desk 2x1"]; e.Kept != "coming" || !slices.Equal(e.Viewers, []int64{1, 2}) {
		t.Errorf("kept again: %+v", e)
	}
	if f.cat.calls != calls {
		t.Error("the calendar was built again for the words")
	}
}

// A kept title is on the calendar of everybody whose rules allow it, and says nothing
// of what they like or follow.
func TestKeptTitlesAreForTheHousehold(t *testing.T) {
	f, k, before := keptFixture(t)
	drama, pg := core.ShowKey(300), core.MovieKey(31)
	f.cat.titles = append(f.cat.titles, episode(drama, "Kept Only", 1, 1, day(12), false, 8), episode(drama, "Kept Only", 1, 2, day(13), false, 8),
		movie(30, "Kept Thriller", day(12), 0, "R", "Thriller"), movie(31, "Kept Comedy", day(12), 0, "PG", "Comedy"))
	f.cat.stored[drama] = core.Title{Key: drama, Type: core.TypeShow, Genres: []string{"Horror"}}
	k.titles.Shows = []core.RatingKey{drama}
	for _, key := range []core.RatingKey{core.MovieKey(30), pg} {
		k.titles.Films[key] = KeptDate{At: day(12), Release: ReleaseCinema}
		k.words[key] = "unreleased"
	}
	k.words[core.EpisodeKey(300, 1, 1)] = "unreleased"
	r := f.get(t, Query{})
	got := byTitle(r)
	if len(got) != len(before)+3 || got["Kept Only 1x1"].Kept != "unreleased" || got["Kept Only 1x2"].Title != "" || r.Shows != 2 || !r.Kept {
		t.Errorf("%v with %d followed shows; before %v", keys(got), r.Shows, keys(before))
	}
	if e := got["Kept Thriller"]; !slices.Equal(e.Viewers, []int64{1, 2}) || !slices.Equal(e.Reasons, []string{ReasonKept}) {
		t.Errorf("a film the kids may not see: %+v", e)
	}
	kids := byTitle(f.get(t, Query{Viewer: 3}))
	if len(kids) != 3 || kids["Kept Comedy"].Kept == "" || kids["Kept Only 1x1"].Kept == "" {
		t.Errorf("the kids' calendar: %v", keys(kids))
	}
	if only := byTitle(f.get(t, Query{KeptOnly: true})); len(only) != 3 {
		t.Errorf("only what is kept: %v", keys(only))
	}
	if len(f.cat.refreshed) != 0 {
		t.Errorf("looking read schedules: %v", f.cat.refreshed)
	}
	// Who may not see what is kept has the calendar as it was, also out of the cache.
	f.svc.o.Kept = func(context.Context) Kept { return nil }
	r = f.get(t, Query{})
	if got := byTitle(r); r.Kept || len(got) != len(before) || got["Night Desk 2x1"].Kept != "" {
		t.Errorf("without: %v", keys(got))
	}
}

// A kept film stands once, at its one date, whatever else it is listed for; and not at
// another date if that one is outside the window.
func TestKeptFilmsStandAtOneDate(t *testing.T) {
	f, k, _ := keptFixture(t)
	listed, liked, away := core.MovieKey(1), core.MovieKey(3), core.MovieKey(2)
	k.titles.Films = map[core.RatingKey]KeptDate{listed: {day(28), ReleaseDigital}, liked: {day(6), ReleaseCinema}, away: {day(1).AddDate(0, 3, 0), ReleaseDigital}}
	k.words[listed], k.words[liked], k.words[away] = "unreleased", "missing", "unreleased"
	for _, tc := range []struct {
		q    Query
		want map[string]string
	}{
		{Query{Types: "movie"}, map[string]string{"Watchlisted Thriller": "2026-11-28 digital", "Popular Drama": "2026-11-06 cinema", "In Cinemas": "2026-11-02 "}},
		{Query{Types: "movie", Movies: "watchlist"}, map[string]string{"Watchlisted Thriller": "2026-11-28 digital"}},
		{Query{Types: "movie", Movies: "watchlist", KeptOnly: true}, map[string]string{"Watchlisted Thriller": "2026-11-28 digital", "Popular Drama": "2026-11-06 cinema"}},
		{Query{Types: "movie", Movies: "hidden", KeptOnly: true}, map[string]string{}},
		{Query{Types: "show"}, nil},
	} {
		r := f.get(t, tc.q)
		if tc.want == nil {
			if slices.ContainsFunc(r.Entries, func(e Entry) bool { return e.Kind == KindMovie }) {
				t.Errorf("%+v has a film", tc.q)
			}
			continue
		}
		got := map[string]string{}
		for _, e := range r.Entries {
			if got[e.Title] != "" {
				t.Errorf("%s is there twice", e.Title)
			}
			got[e.Title] = e.Date + " " + e.Release
		}
		if !maps.Equal(got, tc.want) {
			t.Errorf("%+v: %v, want %v", tc.q, got, tc.want)
		}
	}
	if e := byTitle(f.get(t, Query{}))["Watchlisted Thriller"]; e.State != StateUpcoming || !slices.Equal(e.Reasons, []string{ReasonWatchlist, ReasonKept}) {
		t.Errorf("%+v", e)
	}
}

// What is kept takes no place from what somebody follows, what is not wanted takes none
// at all, and an answer says when there may be more than it has.
func TestKeptTitlesAndTheLimit(t *testing.T) {
	daily := core.ShowKey(300)
	for name, tc := range map[string]struct {
		q         Query
		most      int
		words     int // of the daily show, from its first episode
		has       []string
		entries   int
		truncated bool
	}{
		"room for all": {Query{Types: "show"}, 15, 1, []string{"Daily 1x1", "Night Desk 3x0"}, 6, false},
		"one is wanted, and there is no room to ask for all": {Query{Types: "show"}, 6, 1, []string{"Daily 1x1", "Night Desk 3x0", "Little Engines 1x1"}, 6, true},
		"all are wanted":         {Query{Types: "show"}, 7, 10, []string{"Daily 1x1", "Daily 1x2", "Night Desk 3x0", "Little Engines 1x1"}, 7, true},
		"no room beside":         {Query{Types: "show"}, 4, 10, []string{"Night Desk 2x1", "Night Desk 2x3"}, 4, true},
		"a child, not their own": {Query{Types: "show", Viewer: 2}, 3, 10, []string{"Little Engines 1x1", "Daily 1x1", "Daily 1x2"}, 3, true},
		"only what is kept":      {Query{Types: "show", KeptOnly: true}, 10, 10, []string{"Daily 1x1", "Daily 1x10"}, 10, false},
		"only what is kept, cut": {Query{Types: "show", KeptOnly: true}, 4, 10, []string{"Daily 1x1", "Daily 1x4"}, 4, true},
	} {
		t.Run(name, func(t *testing.T) {
			f, k, _ := keptFixture(t)
			f.svc.maxEntries = tc.most
			k.titles.Shows = []core.RatingKey{daily}
			for n := 1; n <= 10; n++ {
				f.cat.titles = append(f.cat.titles, episode(daily, "Daily", 1, n, day(1+n/6), false, 10))
				if n <= tc.words {
					k.words[core.EpisodeKey(300, 1, n)] = "unreleased"
				}
			}
			r := f.get(t, tc.q)
			got := byTitle(r)
			if len(got) != tc.entries || r.Truncated != tc.truncated {
				t.Errorf("%v, truncated %v; want %d, %v", keys(got), r.Truncated, tc.entries, tc.truncated)
			}
			for _, title := range tc.has {
				if got[title].Title == "" {
					t.Errorf("without %s: %v", title, keys(got))
				}
			}
		})
	}
}

// A film that is only there before it is out at home because it is kept goes with that,
// and one that stays has no release of its own any more.
func TestFilmThatIsNotKeptAnyMore(t *testing.T) {
	f, k, _ := keptFixture(t)
	allowed := f.svc.o.Allowed
	f.svc.o.Allowed = func(ctx context.Context, u *core.User, title *core.Title) bool {
		return allowed(ctx, u, title) && (title.Key != core.MovieKey(1) || core.DetailCollectionPolicy(ctx))
	}
	for _, key := range []core.RatingKey{core.MovieKey(1), core.MovieKey(3)} {
		k.titles.Films[key], k.words[key] = KeptDate{day(20), ReleaseDigital}, "unreleased"
	}
	if got := byTitle(f.get(t, Query{})); got["Watchlisted Thriller"].Release != ReleaseDigital || got["Popular Drama"].Release != ReleaseDigital {
		t.Fatalf("kept: %v", keys(got))
	}
	clear(k.words)
	got := byTitle(f.get(t, Query{}))
	if e, there := got["Popular Drama"]; !there || e.Release != "" || got["Watchlisted Thriller"].Title != "" {
		t.Errorf("not kept: %+v, %v", e, keys(got))
	}
}
