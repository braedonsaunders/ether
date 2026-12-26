package availability

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	_ "github.com/braedonsaunders/ether/internal/localmedia" // its tables
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/store"
)

// episodeServer is a server with one Usenet feed and a clock, on the real catalogue
// and the real judgement of copies.
type episodeServer struct {
	t      *testing.T
	now    time.Time
	cfg    config.Config
	cat    *catalog.Catalog
	svc    *Service
	posts  []core.Release // oldest first
	asked  int            // feed pages
	answer map[string]error
	checks int
}

func (x *episodeServer) FeedSources() []core.ReleaseFeed {
	return []core.ReleaseFeed{{ID: "f", Name: "Feed", Generation: "one", Protocol: core.ProtocolUsenet, Supported: true, DailyLimit: 1000}}
}

func (x *episodeServer) Recent(_ context.Context, _ string, offset, limit int) ([]core.Release, error) {
	x.asked++
	var out []core.Release
	for i := len(x.posts) - 1 - offset; i >= 0 && len(out) < limit; i-- {
		out = append(out, x.posts[i])
	}
	return out, nil
}

type episodeCheck struct {
	*resolver.Service
	x *episodeServer
}

func (c episodeCheck) VerifyFeedCandidate(_ context.Context, _ *core.Title, r core.Release) error {
	c.x.checks++
	return c.x.answer[r.Name]
}

func newEpisodeServer(t *testing.T, now time.Time) *episodeServer {
	t.Helper()
	x := &episodeServer{t: t, now: now, answer: map[string]error{}, cfg: config.Defaults(t.TempDir())}
	x.cfg.Usenet.Providers = []config.UsenetProvider{{Enabled: true, Host: "fake"}}
	clock := func() time.Time { return x.now }
	db := store.OpenTest(t)
	var err error
	if x.cat, err = catalog.New(db, nil, config.Catalog{}, nil, catalog.WithNow(clock)); err != nil {
		t.Fatal(err)
	}
	res := resolver.New(nil, nil, nil, x.cfg, resolver.Options{Now: clock, EpisodeFacts: x.cat.EpisodeFacts, BroadcastEpisodes: x.cat.BroadcastEpisodes, BroadcastTitles: x.cat.BroadcastTitles,
		FilmCopies: func(ctx context.Context, t *core.Title) []core.Release { return x.svc.FilmCopies(ctx, t) },
		FilmShown:  func(ctx context.Context, key core.RatingKey) bool { return x.svc.FilmShown(ctx, key) }})
	t.Cleanup(func() { _ = res.Close() })
	if x.svc, err = New(Deps{DB: db, Config: func() config.Config { return x.cfg }, Feeds: x, Catalog: x.cat, Validator: episodeCheck{res, x}, Now: clock,
		OpenFolders: func(context.Context) ([]core.LibraryID, error) { return []core.LibraryID{1}, nil }}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(x.svc.Close)
	return x
}

// series stores a US series with the listed days of its second season.
func (x *episodeServer) series(id int64, name string, days ...string) {
	x.t.Helper()
	show := core.Title{Key: core.ShowKey(id), Type: core.TypeShow, IDs: core.IDs{TMDB: id}, Title: name, Year: 2025, Language: "en",
		Countries: []string{"United States of America"}, Released: x.at("2025-01-05"), LeafCount: 20}
	put := func(t core.Title) {
		if err := x.cat.UpsertTitle(x.t.Context(), t, true); err != nil {
			x.t.Fatal(err)
		}
	}
	put(show)
	put(core.Title{Key: core.SeasonKey(id, 2), Type: core.TypeSeason, ShowKey: show.Key, ShowTitle: name, Season: 2, Title: "Season 2", Year: 2025, Language: "en", Released: x.at(days[0])})
	for i, day := range days {
		put(core.Title{Key: core.EpisodeKey(id, 2, i+1), Type: core.TypeEpisode, ShowKey: show.Key, ShowIDs: show.IDs, ShowTitle: name, ShowYear: 2025,
			Season: 2, Episode: i + 1, Title: "Harbour", Year: 2026, Language: "en", Released: x.at(day)})
	}
}

func (x *episodeServer) at(s string) time.Time {
	for _, layout := range []string{time.DateOnly, "2006-01-02 15:04"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

func (x *episodeServer) post(name string) core.Release {
	r := core.Release{ID: name, Name: name, Protocol: core.ProtocolUsenet, Indexer: "Feed", Category: 5040, Size: 2 << 30, NZBURL: "https://feed.invalid/" + name, PubDate: x.now}
	x.posts = append(x.posts, r)
	return r
}

// until runs the server a cycle a minute up to that time, in steps of ten minutes.
func (x *episodeServer) until(s string) {
	x.t.Helper()
	for end := x.at(s); ; x.now = x.now.Add(10 * time.Minute) {
		if err := x.svc.Cycle(x.t.Context()); err != nil {
			x.t.Fatal(err)
		}
		if !x.now.Before(end) {
			return
		}
	}
}

func (x *episodeServer) shown(id int64, episode int) bool {
	x.t.Helper()
	ctx := WithDiscoveryMemo(x.t.Context())
	f, err := x.svc.PagingFilter(ctx, core.Filter{Type: core.TypeEpisode})
	if err != nil {
		x.t.Fatal(err)
	}
	page, err := x.cat.Browse(ctx, core.BrowseQuery{Filter: f, Limit: 100, Sort: core.SortReleased})
	if err != nil {
		x.t.Fatal(err)
	}
	for _, t := range page.Items {
		if t.Key == core.EpisodeKey(id, 2, episode) {
			return true
		}
	}
	return false
}

func (x *episodeServer) want(id int64, episode int, shown bool, why string) {
	x.t.Helper()
	if got := x.shown(id, episode); got != shown {
		x.t.Fatalf("%s at %s: shown=%v, want %v", why, x.now.Format("2006-01-02 15:04"), got, shown)
	}
}

func TestAnEpisodeShowsWithItsFirstRealCopyAndNoSooner(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC))
	x.series(1, "Copper Field", "2026-12-13")
	x.series(2, "Day Kiln", "2026-12-13")
	x.series(3, "Empty Reef", "2026-12-11")
	x.until("2026-12-11 08:00")
	x.post("Copper.Field.S02E01.1080p.WEB.H264-QUAY") // two days before the broadcast
	x.post("Day Kiln S02E01 1080p WEB h264")          // a fake: it names nobody
	x.until("2026-12-11 08:40")
	x.want(1, 1, true, "a real copy before the listed day")
	x.want(2, 1, false, "a copy that names nobody, before the day")
	x.until("2026-12-14 02:00")
	x.want(2, 1, false, "the old fake on the day")
	x.post("Day Kiln S02E01 720p HDTV x264")
	x.until("2026-12-14 04:50")
	x.want(2, 1, false, "before the day is over in New York")
	x.until("2026-12-14 05:10")
	x.want(2, 1, true, "after it")
	x.want(3, 1, false, "a date alone")
}

// A queue of twenty checks a day kept real episodes back for hours and days.
func TestWaitingEpisodesDontQueueForTheDaysChecks(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC))
	x.cfg.Availability.Checks = 1
	for id := int64(1); id <= 30; id++ {
		name := "Harbour " + string(rune('A'+id%26)) + string(rune('A'+id/26)) + "x"
		x.series(id, name, "2026-12-11")
		x.post("Harbour." + name[8:] + ".S02E01.1080p.WEB.H264-QUAY")
	}
	x.until("2026-12-11 12:10")
	for id := int64(1); id <= 30; id++ {
		x.want(id, 1, true, "one of thirty new episodes")
	}
}

func TestADeadCopyHidesTheEpisodeAndNoAnswerDoesnt(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC))
	x.series(1, "Dead Reef", "2026-12-11")
	x.series(2, "Busy Reef", "2026-12-13")
	dead, busy := x.post("Dead.Reef.S02E01.1080p.WEB.H264-QUAY"), x.post("Busy.Reef.S02E01.1080p.WEB.H264-QUAY")
	x.answer[dead.Name], x.answer[busy.Name] = core.ErrArticleMissing, core.ErrSourceUnavailable
	x.until("2026-12-11 12:10")
	x.want(1, 1, false, "the only copy is dead")
	x.want(2, 1, true, "nobody could check the real copy")
	x.answer[busy.Name] = core.ErrArticleMissing
	x.until("2026-12-11 18:00")
	x.want(2, 1, false, "the copy has turned out to be dead")
	x.post("Busy.Reef.S02E01.720p.WEB.H264-ORRIN")
	x.until("2026-12-11 18:40")
	x.want(2, 1, true, "a second copy that is there")
	delete(x.answer, busy.Name)
}

func TestAPackShowsNoEpisodeThatIsStillToCome(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 12, 18, 8, 0, 0, 0, time.UTC))
	x.series(1, "Weekly Orchard", "2026-12-10", "2026-12-17", "2026-12-24")
	x.series(2, "Whole Orchard", "2026-12-18", "2026-12-18", "2026-12-18")
	x.post("Weekly.Orchard.S02.1080p.AMZN.WEB-DL.H.264-ORRIN")
	x.post("Whole.Orchard.S02.1080p.NF.WEB-DL.H.264-ORRIN")
	x.until("2026-12-18 08:40")
	x.want(1, 2, true, "the day of the second episode is over")
	x.want(1, 3, false, "the third is a week away")
	for episode := 1; episode <= 3; episode++ {
		x.want(2, episode, true, "a season that is out whole")
	}
}

// Earlier versions kept such a copy but tied it to nothing, because the listed day
// was still to come.
func TestCopiesDroppedByEarlierVersionsAreFoundAgain(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC))
	x.series(1, "Copper Field", "2026-12-13")
	r := x.post("Copper.Field.S02E01.1080p.WEB.H264-QUAY")
	x.posts = nil
	if err := x.svc.retainFeed(t.Context(), x.FeedSources()[0], []core.Release{r}); err != nil {
		t.Fatal(err)
	}
	x.now = x.now.Add(time.Hour)
	if err := x.svc.Cycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	x.want(1, 1, true, "a copy the server had all along")
	if x.asked != 1 {
		t.Fatalf("asked the indexer %d times, want only for its newest page", x.asked)
	}
}

// A server from an earlier version shows some episodes for a fake copy. They go once
// they have been judged by the present rule, whichever version it was.
func TestEpisodesShownForAFakeAreJudgedOnce(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC))
	ctx, feed := t.Context(), x.FeedSources()[0]
	policy := x.svc.currentGatePolicy()
	open := func(id int64, name string, posted time.Time) {
		t.Helper()
		title, err := x.cat.CachedTitle(ctx, core.EpisodeKey(id, 2, 1))
		if err != nil {
			t.Fatal(err)
		}
		r := x.post(name)
		r.PubDate, x.posts = posted, nil
		if err := x.svc.remember(ctx, feed, *title, r, x.svc.policy()); err != nil {
			t.Fatal(err)
		}
		if err := x.svc.openGate(ctx, policy, title.Key, feed.ID, x.now.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	early := x.now.AddDate(0, 0, -2)
	x.series(1, "Day Kiln", "2026-12-13")
	x.series(2, "Copper Field", "2026-12-13")
	x.series(3, "Night Kiln", "2026-12-13")
	x.series(4, "Late Kiln", "2026-12-13")
	open(1, "Day Kiln S02E01 1080p WEB h264", early)
	open(2, "Copper.Field.S02E01.1080p.WEB.H264-QUAY", early)
	open(3, "Night Kiln S02E01 1080p WEB h264", early)
	if _, err := x.svc.db.ExecContext(ctx, `UPDATE availability_releases SET reason=? WHERE rating_key=?`, playbackEvidenceReason, core.EpisodeKey(3, 2, 1)); err != nil {
		t.Fatal(err)
	}
	x.want(1, 1, true, "before anybody has judged it")
	x.until("2026-12-13 12:20")
	x.want(1, 1, false, "shown for a fake")
	if title, err := x.cat.CachedTitle(ctx, core.EpisodeKey(1, 2, 1)); err != nil || !title.Released.Equal(x.at("2026-12-13")) {
		t.Fatalf("the fake's day stays: %v, %v", title, err)
	}
	x.want(2, 1, true, "shown for a real copy")
	x.want(3, 1, true, "somebody has played it")
	x.svc.episodesRejudged = false // as after a start
	open(4, "Late Kiln S02E01 1080p WEB h264", early)
	x.until("2026-12-13 12:40")
	x.want(4, 1, true, "the pass is made once")
}

func TestAnEpisodeInAnOwnFolderIsThereAtOnce(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC))
	x.series(1, "Own Harbour", "2026-12-24", "")
	x.series(2, "Closed Harbour", "2026-12-24")
	for _, q := range []string{
		`INSERT INTO local_roots(id,library_id,path,created_at,updated_at) VALUES(1,1,'/m',1,1)`,
		`INSERT INTO local_files(id,root_id,relpath,match_state,match_kind,title_key,created_at,updated_at) VALUES(1,1,'a.mkv','matched','episode',` + core.ShowKey(1).String() + `,1,1)`,
		`INSERT INTO local_file_episodes(file_id,season,episode) VALUES(1,2,1),(1,2,2)`,
		// The second library isn't for everybody.
		`INSERT INTO local_roots(id,library_id,path,created_at,updated_at) VALUES(2,2,'/n',1,1)`,
		`INSERT INTO local_files(id,root_id,relpath,match_state,match_kind,title_key,created_at,updated_at) VALUES(2,2,'b.mkv','matched','episode',` + core.ShowKey(2).String() + `,1,1),(3,2,'c.mkv','matched','episode',` + core.ShowKey(1).String() + `,1,1)`,
		`INSERT INTO local_file_episodes(file_id,season,episode) VALUES(2,2,1),(3,2,1)`,
	} {
		if _, err := x.svc.db.ExecContext(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	x.until("2026-12-10 12:10")
	x.want(1, 1, true, "a file of the owner two weeks before the day")
	x.want(1, 2, true, "a file of the owner without any date")
	x.want(2, 1, false, "a file in a folder that only some may see")
	if x.checks != 0 {
		t.Fatalf("checked %d copies", x.checks)
	}
}

// Somebody opens the page of an episode days before its listed date. A search finds a
// real copy, and nobody answers when it is checked.
func TestASearchShowsAnEpisodeBeforeItsDay(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC))
	x.series(1, "Copper Field", "2026-12-13", "")
	for episode := 1; episode <= 2; episode++ {
		title, err := x.cat.CachedTitle(t.Context(), core.EpisodeKey(1, 2, episode))
		if err != nil {
			t.Fatal(err)
		}
		r := x.post("Copper.Field.S02E0" + string(rune('0'+episode)) + ".1080p.WEB.H264-QUAY")
		x.posts, x.answer[r.Name] = nil, core.ErrSourceUnavailable
		ctx := core.WithExplicitPlay(t.Context())
		if err := x.svc.RecordSearch(ctx, title, []core.Release{r}); err != nil {
			t.Fatal(err)
		}
	}
	x.until("2026-12-10 12:10")
	x.want(1, 1, true, "found by a search three days ahead")
	x.want(1, 2, true, "found by a search, without any date")
}

// Months later the few saved copies say nothing about an episode: a new search finds
// others.
func TestAnOldEpisodeStaysWhenItsSavedCopyIsGone(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC))
	x.series(1, "Old Harbour", "2026-09-10")
	title, err := x.cat.CachedTitle(t.Context(), core.EpisodeKey(1, 2, 1))
	if err != nil {
		t.Fatal(err)
	}
	x.now = x.at("2026-12-10 12:00")
	r := x.post("Old.Harbour.S02E01.1080p.WEB.H264-QUAY")
	r.PubDate, x.posts, x.answer[r.Name] = x.at("2026-09-11"), nil, core.ErrArticleMissing
	if err := x.svc.remember(t.Context(), x.FeedSources()[0], *title, r, x.svc.policy()); err != nil {
		t.Fatal(err)
	}
	if err := x.svc.openGate(t.Context(), x.svc.currentGatePolicy(), title.Key, searchEvidenceSource, x.now.Unix()); err != nil {
		t.Fatal(err)
	}
	x.until("2026-12-11 12:00")
	x.want(1, 1, true, "an episode of day 90")
}

func TestANewEpisodeGoesBeforeTheChecksOfShownOnes(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC))
	const shown = 600 // more than four passes read
	policy, feed := x.svc.currentGatePolicy(), x.FeedSources()[0]
	x.series(1, "Small Harbour", "2026-12-11")
	tx, err := x.svc.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for i := range shown {
		key := int64(core.EpisodeKey(1000+int64(i), 2, 1))
		if _, err := tx.Exec(`INSERT INTO catalog_titles(key,type,tmdb_id,show_key,season,episode,title,released_ts,popularity,browsable) VALUES(?,'episode',0,?,2,1,'Known',?,500,1)`,
			key, int64(core.ShowKey(1000+int64(i))), x.at("2026-12-10").Unix()); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT INTO availability_gate(policy,rating_key,first_playable_at,source_id,updated_at) VALUES(?,?,?,?,?)`, policy, key, x.now.Unix(), searchEvidenceSource, x.now.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for i := range shown {
		r := core.Release{ID: "known" + core.EpisodeKey(1000+int64(i), 2, 1).String(), Name: "Known.S02E01.1080p.WEB.H264-QUAY", Protocol: core.ProtocolUsenet, NZBURL: "https://feed.invalid/k", Size: 1 << 30, PubDate: x.now}
		if err := x.svc.remember(t.Context(), feed, core.Title{Key: core.EpisodeKey(1000+int64(i), 2, 1), Type: core.TypeEpisode, Popularity: 500}, r, x.svc.policy()); err != nil {
			t.Fatal(err)
		}
	}
	x.post("Small.Harbour.S02E01.1080p.WEB.H264-QUAY")
	if err := x.svc.Cycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	x.want(1, 1, true, "a new episode of a series that few know")
}

// A waiting episode is counted nowhere. Whoever has begun it keeps it, and nobody else
// sees it for that.
func TestAWaitingEpisodeIsNotCountedAndABegunOneStays(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC))
	x.series(1, "Copper Field", "2026-12-10", "2026-12-11")
	x.post("Copper.Field.S02E01.1080p.WEB.H264-QUAY")
	x.until("2026-12-11 12:10")
	ctx, show, waiting := t.Context(), core.ShowKey(1), core.EpisodeKey(1, 2, 2)
	count := func(viewer int64, want int) {
		t.Helper()
		tallies, err := x.cat.AiredEpisodeTallies(ctx, viewer, []core.RatingKey{show}, time.Time{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := tallies[show].Seasons[2].Aired; got != want || tallies[show].Total != want || len(tallies[show].Judge) != 0 {
			t.Fatalf("viewer %d counts %+v, want %d", viewer, tallies[show], want)
		}
	}
	count(7, 1)
	title, err := x.cat.CachedTitle(ctx, show)
	if err != nil || title.LeafCount != 1 {
		t.Fatalf("the series has %d episodes, want 1: %v", title.LeafCount, err)
	}
	begin := func(viewer int64, at time.Time) {
		t.Helper()
		if _, err := x.svc.db.ExecContext(ctx, `INSERT INTO state_watch(user_id,rating_key,view_offset_ns,last_viewed_at,updated_at) VALUES(?,?,1000,?,?)`, viewer, int64(waiting), at.UnixNano(), at.UnixNano()); err != nil {
			t.Fatal(err)
		}
	}
	begin(7, x.now)
	begin(9, x.now.AddDate(0, 0, -100)) // too long ago to look for on every page
	x.now = x.now.Add(time.Minute)
	episode, err := x.cat.CachedTitle(ctx, waiting)
	if err != nil {
		t.Fatal(err)
	}
	for viewer, want := range map[int64]int{7: 1, 8: 0, 9: 0} {
		seen := core.WithCatalogViewer(ctx, &core.User{ID: viewer})
		if got := x.svc.FilterDiscovery(seen, []core.Title{*episode}); len(got) != want {
			t.Errorf("viewer %d sees %d waiting episodes, want %d", viewer, len(got), want)
		}
		// The last check of a page asks this one and refuses the page if they differ.
		if got := x.svc.FilterDiscoveryCurrent(seen, []core.Title{*episode}); len(got) != want {
			t.Errorf("viewer %d keeps %d waiting episodes in the last check, want %d", viewer, len(got), want)
		}
		if f, err := x.svc.PagingFilter(seen, core.Filter{Type: core.TypeEpisode}); err != nil || len(f.AvailabilityKeepKeys) != want {
			t.Errorf("viewer %d keeps %v in lists, want %d: %v", viewer, f.AvailabilityKeepKeys, want, err)
		}
		for _, other := range []core.MediaType{core.TypeMovie, core.TypeShow} {
			if f, err := x.svc.PagingFilter(seen, core.Filter{Type: other}); err != nil || len(f.AvailabilityKeepKeys) != 0 {
				t.Errorf("viewer %d has another %s filter for it: %v, %v", viewer, other, f.AvailabilityKeepKeys, err)
			}
		}
	}
	count(7, 2)
	count(8, 1)
	// Who has begun what is remembered for some seconds, and for both checks alike.
	seen := core.WithCatalogViewer(ctx, &core.User{ID: 8})
	begin(8, x.now)
	for _, step := range []struct {
		after time.Duration
		want  int
	}{{0, 0}, {begunTTL, 1}} {
		x.now = x.now.Add(step.after)
		if a, b := len(x.svc.FilterDiscovery(seen, []core.Title{*episode})), len(x.svc.FilterDiscoveryCurrent(seen, []core.Title{*episode})); a != step.want || b != step.want {
			t.Errorf("%s after viewer 8 has begun it: %d in the page and %d in the last check, want %d", step.after, a, b, step.want)
		}
	}
	if _, err := x.svc.db.ExecContext(ctx, `DELETE FROM state_watch WHERE user_id=8`); err != nil {
		t.Fatal(err)
	}
	x.now = x.now.Add(begunTTL)
	if a, b := len(x.svc.FilterDiscovery(seen, []core.Title{*episode})), len(x.svc.FilterDiscoveryCurrent(seen, []core.Title{*episode})); a != 0 || b != 0 {
		t.Errorf("viewer 8 has nothing begun any more and still sees %d and %d", a, b)
	}
}

// A new copy is often still on its way to the server's provider.
func TestAFreshMissingCopyIsAskedForSoonAgain(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC))
	x.series(1, "Fresh Reef", "2026-12-11")
	r := x.post("Fresh.Reef.S02E01.1080p.WEB.H264-QUAY")
	x.answer[r.Name] = core.ErrArticleMissing
	for minute := range 16 {
		if minute == 8 {
			x.answer[r.Name] = nil
		}
		if err := x.svc.Cycle(t.Context()); err != nil {
			t.Fatal(err)
		}
		if minute < 8 {
			x.want(1, 1, false, "the copy isn't there yet")
		}
		x.now = x.now.Add(time.Minute)
	}
	x.want(1, 1, true, "the copy came after eight minutes")
}

// A known answer stays until there is a new one: no answer doesn't bring back an
// episode whose only copy is gone.
func TestADeadCopyStaysDeadWithoutAnAnswer(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC))
	x.series(1, "Dead Reef", "2026-12-11")
	r := x.post("Dead.Reef.S02E01.1080p.WEB.H264-QUAY")
	x.answer[r.Name] = core.ErrArticleMissing
	x.until("2026-12-11 12:10")
	first := x.checks
	x.answer[r.Name] = core.ErrSourceUnavailable
	for x.now.Before(x.at("2026-12-12 12:00")) {
		x.until(x.now.Add(30 * time.Minute).Format("2006-01-02 15:04"))
		x.want(1, 1, false, "its only copy is dead")
	}
	if first != 2 || x.checks > 10 {
		t.Fatalf("asked a dead copy %d times at first and %d times in a day", first, x.checks)
	}
	x.answer[r.Name] = nil
	x.until("2026-12-13 14:00")
	x.want(1, 1, true, "the copy is there after all")
}
