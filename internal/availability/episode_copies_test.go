package availability

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	_ "github.com/braedonsaunders/ether/internal/localmedia" // its tables
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/store"
)

// episodeServer is a server with one Usenet feed and a clock, on the real catalogue
// and the real judgement of copies.
type episodeServer struct {
	t     *testing.T
	now   time.Time
	cfg   config.Config
	cat   *catalog.Catalog
	svc   *Service
	posts []core.Release // oldest first
	asked int            // feed pages
	// newestOnly answers every page with the newest one.
	newestOnly bool
	down       error // what its feed answers instead
	// nothingBehind gives nothing behind the newest page.
	nothingBehind bool
	answer        map[string]error
	checks        int
	// unfed servers have a source that can only be searched.
	unfed    bool
	limit    int // requests a day; Ether takes a tenth
	searches []core.SearchRequest
}

func (x *episodeServer) FeedSources() []core.ReleaseFeed {
	return []core.ReleaseFeed{{ID: "f", Name: "Feed", Generation: "one", Protocol: core.ProtocolUsenet, Supported: !x.unfed, DailyLimit: max(x.limit, 1000)}}
}

func (x *episodeServer) Recent(_ context.Context, _ string, offset, limit int) ([]core.Release, error) {
	x.asked++
	if x.down != nil {
		return nil, x.down
	}
	if x.newestOnly {
		offset = 0
	}
	if x.nothingBehind && offset > 0 {
		return nil, nil
	}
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
	res := resolver.New(nil, nil, nil, x.cfg, resolver.Options{Now: clock, EpisodeFacts: x.cat.EpisodeFacts, BroadcastEpisodes: x.cat.BroadcastEpisodes, BroadcastTitles: x.cat.BroadcastTitles, EpisodeNumbers: x.cat.EpisodeNumbers,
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
	page, err := x.cat.Browse(ctx, core.BrowseQuery{Filter: f, Limit: 1000, Sort: core.SortReleased})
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

// Without a date and without a posting time a copy that names nobody counts from the
// moment the server first saw it, or its episode would never show.
func TestAnEpisodeWithoutAnyDateShowsAWeekAfterItsCopyCame(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC))
	x.series(1, "Dateless Reef", "")
	x.post("Dateless Reef S02E01 1080p WEB h264")
	x.posts[0].PubDate = time.Time{}
	x.until("2026-12-11 12:10")
	for hours := 12; hours <= 7*24+36; hours += 12 {
		x.now = x.at("2026-12-11 12:00").Add(time.Duration(hours) * time.Hour)
		if err := x.svc.Cycle(t.Context()); err != nil {
			t.Fatal(err)
		}
		if hours < 7*24 {
			x.want(1, 1, false, "nobody can say yet that it is out")
		}
	}
	x.want(1, 1, true, "a week after its copy came")
}

// An earlier version showed it at once, and what is shown stays.
func TestAnEpisodeWithoutAnyDateThatIsShownStays(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC))
	ctx, feed := t.Context(), x.FeedSources()[0]
	x.series(1, "Dateless Reef", "")
	title, err := x.cat.CachedTitle(ctx, core.EpisodeKey(1, 2, 1))
	if err != nil {
		t.Fatal(err)
	}
	r := x.post("Dateless Reef S02E01 1080p WEB h264")
	r.PubDate, x.posts = time.Time{}, nil
	if err := x.svc.remember(ctx, feed, *title, r, x.svc.policy()); err != nil {
		t.Fatal(err)
	}
	if err := x.svc.openGate(ctx, x.svc.currentGatePolicy(), title.Key, feed.ID, x.now.Unix()); err != nil {
		t.Fatal(err)
	}
	for range 10 {
		if err := x.svc.Cycle(ctx); err != nil {
			t.Fatal(err)
		}
		x.want(1, 1, true, "shown before the update")
		x.now = x.now.Add(6 * time.Hour)
	}
	if !x.svc.episodesRejudged {
		t.Fatal("the open episodes were never judged again")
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
	x.exec(`INSERT INTO catalog_alt_titles(key,title) VALUES(?,'Tagofen')`, int64(core.ShowKey(1)))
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
	x.svc.episodesRejudged, x.svc.feedAgain = false, feedRereading{} // as after a start
	open(4, "Late Kiln S02E01 1080p WEB h264", early)
	x.until("2026-12-13 12:40")
	x.want(4, 1, true, "the pass is made once")
}

// The earlier version showed the episode for a fake copy and tied the real one, which
// carries another title of the series, to nothing. It stays open all the time.
func TestAnEpisodeOpenedForAFakeStaysForItsStoredRealCopy(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC))
	ctx, feed := t.Context(), x.FeedSources()[0]
	x.series(1, "Nytt på Kaien", "2026-12-13")
	if _, err := x.svc.db.ExecContext(ctx, `INSERT INTO catalog_alt_titles(key,title) VALUES(?,'Nytt Paa Kaien')`, int64(core.ShowKey(1))); err != nil {
		t.Fatal(err)
	}
	title, err := x.cat.CachedTitle(ctx, core.EpisodeKey(1, 2, 1))
	if err != nil {
		t.Fatal(err)
	}
	fake, real := x.post("Nytt pa Kaien S02E01 1080p WEB h264"), x.post("Nytt.Paa.Kaien.S02E01.1080p.WEB.H264-QUAY")
	x.posts = nil
	fake.PubDate, real.PubDate = x.now.AddDate(0, 0, -2), x.now.AddDate(0, 0, -1)
	if err := x.svc.retainFeed(ctx, feed, []core.Release{fake, real}); err != nil {
		t.Fatal(err)
	}
	if err := x.svc.remember(ctx, feed, *title, fake, x.svc.policy()); err != nil {
		t.Fatal(err)
	}
	if err := x.svc.openGate(ctx, x.svc.currentGatePolicy(), title.Key, feed.ID, x.now.Unix()); err != nil {
		t.Fatal(err)
	}
	for range 6 {
		if err := x.svc.Cycle(ctx); err != nil {
			t.Fatal(err)
		}
		x.want(1, 1, true, "its real copy has been here all along")
		x.now = x.now.Add(time.Minute)
	}
	if !x.svc.episodesRejudged {
		t.Fatal("it was never judged again")
	}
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
	if _, err := x.svc.PagingFilter(core.WithCatalogViewer(ctx, &core.User{ID: 10}), core.Filter{Type: core.TypeMovie}); err != nil {
		t.Fatal(err)
	}
	if _, asked := x.svc.begun[10]; asked {
		t.Error("looked for begun episodes for a list that has none")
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
	// A position counts at once, and stays when it is stored while the list is remembered.
	fourth := core.WithCatalogViewer(ctx, &core.User{ID: 4})
	begunNow := func() int { return len(x.svc.FilterDiscoveryCurrent(fourth, []core.Title{*episode})) }
	if got := begunNow(); got != 0 {
		t.Errorf("viewer 4 has begun nothing and sees %d", got)
	}
	x.svc.d.PendingPlays = func(int64) []core.RatingKey { return []core.RatingKey{waiting, core.EpisodeKey(1, 2, 1)} }
	if got := begunNow(); got != 1 {
		t.Errorf("viewer 4 has begun it a moment ago and sees %d", got)
	}
	begin(4, x.now)
	x.svc.d.PendingPlays = nil
	if got := begunNow(); got != 1 {
		t.Errorf("the position of viewer 4 is stored and they see %d", got)
	}
	if _, err := x.svc.db.ExecContext(ctx, `DELETE FROM state_watch WHERE user_id=8`); err != nil {
		t.Fatal(err)
	}
	x.now = x.now.Add(begunTTL)
	if a, b := len(x.svc.FilterDiscovery(seen, []core.Title{*episode})), len(x.svc.FilterDiscoveryCurrent(seen, []core.Title{*episode})); a != 0 || b != 0 {
		t.Errorf("viewer 8 has nothing begun any more and still sees %d and %d", a, b)
	}
}

// searchOnly turns the server into one that nobody tells about new episodes. answer is
// what its only source says; nil lets it answer. Each search costs one request.
func (x *episodeServer) searchOnly(answer func() error) {
	x.unfed = true
	x.svc.d.Search = func(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
		if err := core.SpendBackground(ctx, "hit", "f", 1); err != nil {
			return nil, err
		}
		if answer != nil {
			if err := answer(); err != nil {
				return nil, err
			}
		}
		x.searches = append(x.searches, req)
		var out []core.Release
		for _, r := range x.posts {
			info := releaseparse.Parse(r.Name)
			if releaseparse.TitlesMatch(info.Title, req.Title) && (req.Type == core.TypeMovie || (req.Episode == 0) == info.FullSeason) {
				out = append(out, r)
			}
		}
		return out, nil
	}
}

func (x *episodeServer) watches(id int64) {
	x.t.Helper()
	before := core.EpisodeKey(id, 1, 9)
	if err := x.cat.UpsertTitle(x.t.Context(), core.Title{Key: before, Type: core.TypeEpisode, ShowKey: core.ShowKey(id), Season: 1, Episode: 9, Title: "Before", Released: x.at("2026-06-01")}, true); err != nil {
		x.t.Fatal(err)
	}
	if _, err := x.svc.db.ExecContext(x.t.Context(), `INSERT INTO state_watch(user_id,rating_key,view_count,last_viewed_at,updated_at) VALUES(7,?,1,?,1)`, int64(before), x.now.UnixNano()); err != nil {
		x.t.Fatal(err)
	}
}

func seriesName(id int64) string {
	return "Harbour " + string(rune('A'+id%26)) + string(rune('A'+id/26)) + "x"
}

func TestASearchOnlyServerLooksForDueEpisodes(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 12, 11, 4, 0, 0, 0, time.UTC))
	x.searchOnly(nil)
	x.series(1, "Copper Field", "2026-12-11")
	x.series(2, "Empty Reef", "2026-12-11")
	x.series(3, "Old Harbour", "2026-12-08")
	x.series(4, "Known Field", "2026-12-11")
	x.watches(1)
	x.want(3, 1, true, "an episode of three days ago")
	x.want(1, 1, false, "the date alone")
	x.post("Copper.Field.S02E01.1080p.WEB.H264-QUAY")
	x.post("Known.Field.S02E01.1080p.WEB.H264-QUAY")
	x.until("2026-12-11 12:00")
	x.want(1, 1, true, "a real copy of what somebody waits for")
	x.want(4, 1, false, "nobody waits for it, and its evening is still to come")
	for _, req := range x.searches {
		if req.IDs.TMDB != 1 {
			t.Fatalf("searched for %+v before its day is over", req)
		}
	}
	x.until("2026-12-12 05:30")
	x.want(4, 1, true, "the day is over in New York and a copy is there")
	x.until("2026-12-12 23:50")
	x.want(2, 1, false, "no copy, less than two days after the date")
	x.until("2026-12-13 00:00")
	x.want(2, 1, true, "two days after the date")
}

// Requests are what such a server is short of. This source answers for a season with
// packs only.
func TestASingleDueEpisodeCostsOneRequest(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 12, 12, 5, 30, 0, 0, time.UTC))
	x.searchOnly(nil)
	x.series(1, "Copper Field", "2026-12-11", "2026-12-12", "2026-12-19")
	x.series(2, "Empty Reef", "2026-12-11")
	x.series(3, "Old Harbour", "2026-12-11", "2026-12-11")
	x.post("Copper.Field.S02E01.1080p.WEB.H264-QUAY")
	x.post("Copper.Field.S02E02.1080p.WEB.H264-QUAY")
	x.post("Old.Harbour.S02E01.1080p.WEB.H264-QUAY")
	x.post("Old.Harbour.S02E02.1080p.WEB.H264-QUAY")
	x.until("2026-12-12 05:50")
	asked := map[int64][]int{}
	for _, req := range x.searches {
		asked[req.IDs.TMDB] = append(asked[req.IDs.TMDB], req.Episode)
	}
	if want := map[int64][]int{1: {1}, 2: {1}, 3: {0, 1}}; !reflect.DeepEqual(asked, want) {
		t.Fatalf("asked for episodes %v, want %v", asked, want)
	}
	x.want(1, 1, true, "its own copy")
	x.want(1, 2, true, "the answer named the neighbour's copy, too")
	x.want(1, 3, false, "next week's")
	x.want(3, 2, true, "named in the answer for the first one")
}

func TestWhatSomebodyWaitsForIsSearchedFirst(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 12, 12, 5, 0, 0, 0, time.UTC))
	x.searchOnly(nil)
	x.limit = 10000
	for id := int64(1); id <= 40; id++ {
		x.series(id, seriesName(id), "2026-12-11")
	}
	x.watches(33)
	x.until("2026-12-12 05:50")
	if len(x.searches) == 0 || x.searches[0].IDs.TMDB != 33 {
		t.Fatalf("first searched for %+v, want the series somebody watches", x.searches[:min(1, len(x.searches))])
	}
	seasons := map[int64]bool{}
	for _, req := range x.searches {
		seasons[req.IDs.TMDB] = true
	}
	if len(seasons) != seasonRevealHourlyMax {
		t.Fatalf("searched for %d seasons in an hour, want %d", len(seasons), seasonRevealHourlyMax)
	}
	// Whoever opens a season doesn't wait for its turn, and takes nobody's.
	opened := int64(1)
	for ; seasons[opened]; opened++ {
	}
	x.svc.RevealTitleSeason(core.SeasonKey(opened, 2))
	x.svc.bg.Wait()
	if last := x.searches[len(x.searches)-1]; last.IDs.TMDB != opened {
		t.Fatalf("the opened season wasn't searched: %+v", last)
	}
	made, err := x.svc.dueSearchesMade(t.Context(), x.now)
	if err != nil || len(made) != seasonRevealHourlyMax {
		t.Fatalf("%d turns are taken, want %d: %v", len(made), seasonRevealHourlyMax, err)
	}
	// Nobody is asked for twice before everybody was asked for once.
	x.until("2026-12-12 07:00")
	made, err = x.svc.dueSearchesMade(t.Context(), x.now)
	if err != nil || len(made) != 40 {
		t.Fatalf("%d of 40 seasons were searched in two hours: %v", len(made), err)
	}
}

// By default a source gets a hundred requests a day, fewer than there are new episodes.
func TestAHundredSearchesADayDontLetTheDateDecideInTheMorning(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC))
	x.searchOnly(nil)
	for id := int64(1); id <= 150; id++ {
		x.series(id, seriesName(id), "2026-12-10", "2026-12-11")
	}
	x.watches(150)
	x.post("Harbour." + seriesName(150)[8:] + ".S02E02.1080p.WEB.H264-QUAY")
	x.until("2026-12-11 05:40")
	x.want(150, 2, true, "what somebody waits for, while others use up their half")
	for x.now.Before(x.at("2026-12-12 04:30")) {
		x.until(x.now.Add(4 * time.Hour).Format("2006-01-02 15:04"))
		if x.now.Before(x.at("2026-12-12 05:00")) {
			x.want(1, 2, false, "an evening episode before its day is over")
		}
	}
	x.want(1, 1, true, "the day of the first one is over and no search is left")
	x.until("2026-12-12 05:10")
}

func TestAPauseOrAnOutageOfASourceOpensNothing(t *testing.T) {
	for name, down := range map[string]error{
		"a pause":   fmt.Errorf("%w: %w", core.ErrBudgetExhausted, &core.SourceCooldownError{Account: "add-on", Until: time.Date(2026, 12, 12, 5, 10, 0, 0, time.UTC), Cause: core.ErrBudgetExhausted}),
		"an outage": core.ErrSourceUnavailable,
	} {
		t.Run(name, func(t *testing.T) {
			x := newEpisodeServer(t, time.Date(2026, 12, 12, 5, 0, 0, 0, time.UTC))
			x.searchOnly(func() error {
				if x.now.Before(x.at("2026-12-12 05:10")) {
					return down
				}
				return nil
			})
			x.series(1, "Copper Field", "2026-12-11")
			x.series(2, "Empty Reef", "2026-12-11")
			x.post("Copper.Field.S02E01.1080p.WEB.H264-QUAY")
			x.until("2026-12-12 05:00")
			x.want(1, 1, false, "nobody has looked yet")
			x.until("2026-12-12 05:50")
			x.want(1, 1, true, "the turn wasn't lost")
			x.want(2, 1, false, "no copy, and searches are left")
		})
	}
	x := newEpisodeServer(t, time.Date(2026, 12, 12, 4, 0, 0, 0, time.UTC))
	x.searchOnly(func() error { return core.ErrBudgetExhausted })
	x.series(1, "Copper Field", "2026-12-11", "2026-12-12")
	x.watches(1)
	x.until("2026-12-12 04:50")
	x.want(1, 1, false, "no search is left, and the day isn't over in New York")
	x.until("2026-12-12 05:10")
	x.want(1, 1, true, "no search is left, and the day is over")
	x.want(1, 2, false, "the next day has only begun")
}

func TestWhatASearchOnlyServerShowsAtTheUpdateStays(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC))
	x.searchOnly(nil)
	// A database of an earlier version doesn't say since when episodes need a copy.
	since, saved := loadDueEpisodesSince(x.svc.db, x.now, false)
	x.svc.dueEpisodesSince.Store(since.Unix())
	x.svc.due.saved = saved
	x.series(1, "Copper Field", "2026-12-11", "2026-12-12")
	x.want(1, 1, true, "shown before the update")
	x.until("2026-12-12 12:00")
	x.want(1, 1, true, "a day later")
	x.want(1, 2, false, "an episode of after the update")
	if since, saved := loadDueEpisodesSince(x.svc.db, x.now, false); !saved || !since.Equal(x.at("2026-12-11 12:00")) {
		t.Fatalf("the next start reads %s, saved=%v", since, saved)
	}
}

func (x *episodeServer) secondServer() *Service {
	x.t.Helper()
	d := x.svc.d
	d.Clustered = true
	second, err := New(d)
	if err != nil {
		x.t.Fatal(err)
	}
	x.t.Cleanup(second.Close)
	return second
}

// The other servers read the dates behind the pages, however long the database takes.
func TestAPageDoesntWaitForTheDatesOfAnotherServer(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC))
	x.searchOnly(nil)
	x.series(1, "Quiet Harbour", "2026-12-10", "2026-12-11")
	x.until("2026-12-11 12:00")
	second := x.secondServer()
	stored, asked, answer := second.storedShownDates, make(chan struct{}), make(chan struct{})
	reads := 0
	second.storedShownDates = func(ctx context.Context) (int64, int64, error) {
		reads++
		close(asked)
		<-answer
		return stored(context.WithoutCancel(ctx))
	}
	x.svc = second
	x.want(1, 1, false, "a first page")
	x.now = x.now.Add(2 * time.Minute)
	noted := x.at("2026-12-10").Unix()
	x.exec(`UPDATE availability_episode_gate SET cutoff_ts=?`, noted)
	for range 10 {
		x.want(1, 1, false, "a page while the database doesn't answer")
	}
	<-asked
	if second.episodeGateCutoff.Load() == noted {
		t.Fatal("the date is there without an answer")
	}
	close(answer)
	second.bg.Wait()
	if got := second.episodeGateCutoff.Load(); got != noted || reads != 1 {
		t.Fatalf("read %s in %d readings, want %s in one", time.Unix(got, 0).UTC(), reads, time.Unix(noted, 0).UTC())
	}
}

// An owner adds an indexer with a feed after two months without one.
func TestWhatShowedByItsDateStaysWhenAFeedIsAdded(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC))
	x.searchOnly(nil)
	var days []string
	for n := range 20 {
		days = append(days, x.now.AddDate(0, 0, 3*n).Format(time.DateOnly))
	}
	x.series(1, "Quiet Harbour", append(days, "2026-12-10", "2026-12-14")...)
	// A second server on the database, which leaves the cycles to the first.
	second := x.secondServer()
	for x.now.Before(x.at("2026-12-10 12:00")) {
		if err := x.svc.Cycle(t.Context()); err != nil {
			t.Fatal(err)
		}
		x.now = x.now.Add(6 * time.Hour)
	}
	first := x.svc
	for _, x.svc = range []*Service{first, second} {
		x.want(1, 20, true, "shown by its date")
	}
	x.unfed = false
	x.svc = first
	x.until("2026-12-10 13:00")
	for _, x.svc = range []*Service{second, first} {
		for n := range days {
			x.want(1, n+1, true, "shown by its date before there was a feed")
		}
		x.want(1, 21, false, "its day has only begun")
	}
	x.until("2026-12-14 13:00")
	x.want(1, 22, false, "with a feed a new one needs a copy")
	var cutoff int64
	if err := x.svc.db.QueryRowContext(t.Context(), `SELECT cutoff_ts FROM availability_episode_gate`).Scan(&cutoff); err != nil || cutoff < x.at("2026-12-07").Unix() || cutoff > x.at("2026-12-10").Unix() {
		t.Fatalf("the next start reads %s: %v", time.Unix(cutoff, 0).UTC(), err)
	}
}

// An indexer that is switched off for a while isn't a server without a feed.
func TestAFeedThatIsOffForADayChangesNothing(t *testing.T) {
	for days, stays := range map[int]bool{1: false, 4: true} {
		x := newEpisodeServer(t, time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC))
		x.series(1, "Quiet Harbour", "2026-12-10") // old enough to show by its date within that day
		x.until("2026-12-11 12:10")
		x.want(1, 1, false, "no copy")
		x.unfed = true
		x.svc.d.Search = nil
		for range days * 4 {
			x.now = x.now.Add(6 * time.Hour)
			if err := x.svc.Cycle(t.Context()); err != nil {
				t.Fatal(err)
			}
			x.svc.noFeedSince = nil // as after a start
		}
		x.unfed = false
		x.now = x.now.Add(time.Minute)
		if err := x.svc.Cycle(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := x.shown(1, 1); got != stays {
			t.Errorf("after %d days without the feed: shown=%v, want %v", days, got, stays)
		}
	}
}

// Slow sources are asked beside the checks, so whoever opens a page doesn't wait for
// the searches of others.
func TestAnOpenedPageDoesntWaitForTheSearchesOfOthers(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 12, 12, 6, 0, 0, 0, time.UTC))
	x.series(1, "Slow Harbour", "2026-12-11")
	x.series(2, "Copper Field", "2026-12-11")
	r := x.post("Copper.Field.S02E01.1080p.WEB.H264-QUAY")
	x.unfed = true
	asked, release := make(chan struct{}), make(chan struct{})
	x.svc.d.Search = func(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
		if req.IDs.TMDB == 1 {
			close(asked)
			<-release
			return nil, nil
		}
		return []core.Release{r}, nil
	}
	if _, err := x.svc.db.ExecContext(t.Context(), `UPDATE catalog_titles SET popularity=CASE key WHEN ? THEN 9 ELSE 1 END`, int64(core.ShowKey(1))); err != nil {
		t.Fatal(err)
	}
	x.svc.startDueSearches(t.Context())
	<-asked
	x.svc.searchOpenedSeason(t.Context(), core.SeasonKey(2, 2))
	select {
	case <-x.svc.wake:
	default:
		t.Error("nobody is told that a copy was found")
	}
	if err := x.svc.cycle(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	x.want(2, 1, true, "found while others are still searched for")
	close(release)
	x.svc.bg.Wait()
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

// The first episode of a new season can be here before its season, and then no total has it.
func TestAWaitingEpisodeWithoutItsSeasonLowersNoCount(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC))
	x.series(1, "Copper Field", "2026-11-10", "2026-11-17", "2026-12-11")
	ctx, show := t.Context(), core.ShowKey(1)
	count := func() (total int, seasons int) {
		t.Helper()
		title, err := x.cat.CachedTitle(ctx, show)
		if err != nil {
			t.Fatal(err)
		}
		return title.LeafCount, title.ChildCount
	}
	before, seasons := count()
	next := core.Title{Key: core.EpisodeKey(1, 3, 1), Type: core.TypeEpisode, ShowKey: show, ShowTitle: "Copper Field", Season: 3, Episode: 1, Title: "Next", Language: "en", Released: x.at("2026-12-11")}
	if err := x.cat.UpsertTitle(ctx, next, true); err != nil {
		t.Fatal(err)
	}
	if after, now := count(); after != before || now != seasons {
		t.Errorf("%d episodes in %d seasons, before the waiting one came %d in %d", after, now, before, seasons)
	}
}
