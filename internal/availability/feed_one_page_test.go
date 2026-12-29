package availability

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// endingFeed gives its newest releases and behind them what an indexer without older
// pages gives: nothing.
type endingFeed struct {
	source core.ReleaseFeed
	items  []core.Release // newest first
	page   int            // so many at once
	pages  bool           // it has older pages
	empty  bool           // it gives nothing at all
	late   time.Duration  // so much is its clock behind
	fresh  bool           // it names every release otherwise each time
	asked  []int          // offsets
}

func (f *endingFeed) FeedSources() []core.ReleaseFeed { return []core.ReleaseFeed{f.source} }

func (f *endingFeed) Recent(ctx context.Context, id string, offset, limit int) ([]core.Release, error) {
	if err := core.SpendBackground(core.WithIndexerPurpose(ctx, core.IndexerPurposeFeed), "hit", id, 1); err != nil {
		return nil, err
	}
	f.asked = append(f.asked, offset)
	if f.empty || offset > 0 && !f.pages || offset >= len(f.items) {
		return nil, nil
	}
	out := slices.Clone(f.items[offset:min(len(f.items), offset+min(limit, f.page))])
	for i := range out {
		if f.fresh {
			out[i].ID = fmt.Sprintf("%s-%d", out[i].ID, len(f.asked))
		}
		if !out[i].PubDate.IsZero() {
			out[i].PubDate = out[i].PubDate.Add(-f.late)
		}
	}
	return out, nil
}

// post adds n releases, evenly within the time until now.
func (f *endingFeed) post(now time.Time, n int, within time.Duration, dated bool) {
	for i := n - 1; i >= 0; i-- {
		r := core.Release{ID: fmt.Sprintf("r%d", len(f.items)), Name: "Unheard.Quarry", Indexer: "Fake"}
		if dated {
			r.PubDate = now.Add(-within * time.Duration(i) / time.Duration(n))
		}
		f.items = append([]core.Release{r}, f.items...)
	}
}

// Whatever an indexer answers behind its newest releases: if the last known one isn't
// among them and nothing is as old as the last look, something was missed.
func TestAFeedThatEndsBeforeTheLastLookHasMissedSomething(t *testing.T) {
	const quiet, missed = false, true
	hour := time.Hour
	for _, c := range []struct {
		name    string
		page    int
		undated bool
		one     bool          // a built-in site
		history bool          // the walk through what was posted before is on
		before  int           // releases at the first look
		posted  int           // releases until the second
		after   time.Duration // between both
		late    time.Duration // so much is the feed's clock behind
		change  func(*endingFeed)
		want    bool
		onePage bool
	}{
		{name: "nothing behind a full page", page: 100, before: 300, posted: 150, after: hour, want: missed, onePage: true},
		{name: "the same with the walk through history", page: 100, before: 300, posted: 150, after: hour, history: true, want: missed, onePage: true},
		{name: "a short page", page: 50, before: 300, posted: 60, after: hour, want: missed, onePage: true},
		{name: "a built-in site", page: 100, one: true, before: 300, posted: 150, after: hour, want: missed, onePage: true},
		{name: "26 days off", page: 100, before: 300, posted: 1584, after: 26 * 24 * hour, want: missed},
		{name: "a full page without dates", page: 100, undated: true, before: 300, posted: 150, after: hour, want: missed, onePage: true},
		{name: "a clock eight hours behind", page: 100, before: 300, posted: 150, after: hour, want: missed, onePage: true, late: 8 * hour},
		{name: "other names for the same releases", page: 100, before: 300, posted: 6, after: hour, want: quiet,
			change: func(f *endingFeed) { f.fresh = true }},

		{name: "one new release", page: 100, before: 300, posted: 1, after: hour, want: quiet},
		{name: "exactly the last known at the end of the page", page: 100, before: 300, posted: 99, after: hour, want: quiet},
		{name: "ten releases in all", page: 100, before: 9, posted: 1, after: hour, want: quiet},
		{name: "a short page without dates and with other names", page: 50, undated: true, before: 300, posted: 6, after: hour, want: quiet,
			change: func(f *endingFeed) { f.fresh = true }},
		{name: "a quiet week", page: 100, before: 300, posted: 90, after: 7 * 24 * hour, want: quiet},
		{name: "the last known release is gone", page: 100, before: 300, posted: 20, after: hour, want: quiet,
			change: func(f *endingFeed) { f.items = slices.Delete(f.items, 20, 21) }},
		{name: "it is gone and nothing has a date", page: 100, undated: true, before: 300, posted: 20, after: hour, want: quiet,
			change: func(f *endingFeed) { f.items = slices.Delete(f.items, 20, 21) }},
		{name: "it is gone and older pages exist", page: 100, before: 300, posted: 150, after: hour, want: quiet,
			change: func(f *endingFeed) { f.items, f.pages = slices.Delete(f.items, 150, 151), true }},
		{name: "a new feed", page: 100, before: 0, posted: 150, after: hour, want: quiet},
		{name: "a changed indexer", page: 100, before: 300, posted: 150, after: hour, want: quiet,
			change: func(f *endingFeed) { f.source.Generation = "two" }},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := setup(t)
			x.s.hasCatalogTitles = true
			if _, err := x.s.db.Exec(`CREATE TABLE IF NOT EXISTS catalog_meta(k TEXT PRIMARY KEY, v TEXT NOT NULL)`); err != nil {
				t.Fatal(err)
			}
			x.c.Availability.CatchUp, x.c.Availability.Verify = c.history, false
			f := &endingFeed{source: x.f.sources[0], page: c.page, late: c.late}
			f.source.SinglePage, f.source.UnlimitedDailyLimit, f.source.DailyFeedLimit = c.one, true, 500
			x.s.d.Feeds = f
			look := func() {
				t.Helper()
				if err := x.s.syncFeed(t.Context(), f.source, true); err != nil {
					t.Fatal(err)
				}
			}
			f.post(x.now, c.before, 24*time.Hour, !c.undated)
			look()
			first := x.now
			if at := readStamp(t.Context(), x.s.db, feedSkippedKey+"movie"); !at.IsZero() {
				t.Fatal("the first look has missed something")
			}
			x.now = x.now.Add(c.after)
			f.post(x.now, c.posted, c.after, !c.undated)
			if c.change != nil {
				c.change(f)
			}
			look()
			skipped := readStamp(t.Context(), x.s.db, feedSkippedKey+"movie")
			if got := !skipped.IsZero(); got != c.want {
				t.Errorf("missed something: %v, want %v (offsets %v)", got, c.want, f.asked)
			}
			if from := readStamp(t.Context(), x.s.db, feedSkippedFromKey+"movie"); c.want && !from.Equal(first.Add(-feedGapSpare)) {
				t.Errorf("the gap began at %v, want the last look at %v", from, first)
			}
			if got := !x.s.onePageSince(t.Context(), f.source).IsZero(); got != c.onePage {
				t.Errorf("a feed that loses releases between two looks: %v, want %v", got, c.onePage)
			}
			var gap int
			if err := x.s.db.QueryRow(`SELECT gap FROM availability_feeds`).Scan(&gap); err != nil || gap != 0 {
				t.Errorf("a gap that nothing can fill is open: %d, %v", gap, err)
			}
			// Nothing more is missed when nothing more was posted.
			x.now = x.now.Add(time.Hour)
			look()
			if again := readStamp(t.Context(), x.s.db, feedSkippedKey+"movie"); !again.Equal(skipped) {
				t.Errorf("missed something again at %v", again)
			}
		})
	}
}

// An indexer that gives nothing for a moment has failed. That is no end of anything, and
// what was missed until it answers again is still noticed.
func TestAnEmptyFirstPageIsAFailure(t *testing.T) {
	x := setup(t)
	x.s.hasCatalogTitles = true
	if _, err := x.s.db.Exec(`CREATE TABLE IF NOT EXISTS catalog_meta(k TEXT PRIMARY KEY, v TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	x.c.Availability.CatchUp, x.c.Availability.Verify = false, false
	f := &endingFeed{source: x.f.sources[0], page: 100}
	x.s.d.Feeds = f
	f.post(x.now, 200, 24*time.Hour, true)
	if err := x.s.syncFeed(t.Context(), f.source, true); err != nil {
		t.Fatal(err)
	}
	last := x.now
	for _, posted := range []int{5, 150} {
		x.now, f.empty = x.now.Add(30*time.Minute), true
		if err := x.s.syncFeed(t.Context(), f.source, true); err == nil {
			t.Error("an empty first page passed for an answer")
		}
		if at := readStamp(t.Context(), x.s.db, feedSkippedKey+"movie"); !at.IsZero() {
			t.Fatal("an empty first page passed for a gap")
		}
		x.now, f.empty = x.now.Add(30*time.Minute), false
		f.post(x.now, posted, time.Hour, true)
		if err := x.s.syncFeed(t.Context(), f.source, true); err != nil {
			t.Fatal(err)
		}
		missed := !readStamp(t.Context(), x.s.db, feedSkippedKey+"movie").IsZero()
		if missed != (posted == 150) {
			t.Errorf("after %d new releases: missed something: %v", posted, missed)
		}
		if from := readStamp(t.Context(), x.s.db, feedSkippedFromKey+"movie"); missed && !from.Equal(last.Add(-feedGapSpare)) {
			t.Errorf("the gap began at %v, want %v", from, last)
		}
		last = x.now
	}
}

// An indexer with older pages that once gives nothing behind its newest isn't taken for
// one without: a day later it is asked again, and the first page that comes proves it.
func TestAnIndexerWithOlderPagesIsRecognizedAgain(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC))
	f := &endingFeed{page: 100, source: x.FeedSources()[0]}
	x.svc.d.Feeds = f
	f.post(x.now, 200, 24*time.Hour, true)
	x.until("2026-12-11 00:30")
	f.post(x.now, 150, 20*time.Minute, true)
	x.until("2026-12-11 02:00")
	if x.svc.onePageSince(t.Context(), f.source).IsZero() {
		t.Fatal("not noticed")
	}
	f.pages = true
	behind := func() (n int) {
		for _, offset := range f.asked {
			if offset > 0 {
				n++
			}
		}
		return n
	}
	before := behind()
	f.post(x.now, 150, 20*time.Minute, true)
	x.until("2026-12-11 12:00")
	if n := behind(); n != before {
		t.Errorf("asked for older pages %d times on the same day", n-before)
	}
	x.until("2026-12-12 02:00")
	f.post(x.now, 150, 20*time.Minute, true)
	x.until("2026-12-12 04:00")
	if behind() == before || !x.svc.onePageSince(t.Context(), f.source).IsZero() {
		t.Errorf("still taken for one without older pages, asked %d times for them", behind()-before)
	}
	var n int
	if err := x.svc.db.QueryRow(`SELECT COUNT(*) FROM availability_feed_items`).Scan(&n); err != nil || n < 300 {
		t.Errorf("%d releases are here (%v)", n, err)
	}
}

// All the pages that such a feed may be asked for become looks at its newest, never more
// often than every ten minutes or than an owner with numbers of their own wants.
func TestAFeedWithoutOlderPagesIsReadMoreOften(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name          string
		daily, pages  int
		unlimited     bool
		custom        int // the owner's minutes
		usual, faster time.Duration
	}{
		{name: "1,000 a day", daily: 1000, pages: 50, usual: 57*time.Minute + 36*time.Second, faster: 28*time.Minute + 48*time.Second},
		{name: "3,000 a day", daily: 3000, pages: 150, usual: 30 * time.Minute, faster: 10 * time.Minute},
		{name: "unlimited", unlimited: true, pages: 500, usual: 30 * time.Minute, faster: 10 * time.Minute},
		{name: "50 a day", daily: 50, pages: 48, usual: 12 * time.Hour, faster: 12 * time.Hour},
		{name: "an owner's 45 minutes", daily: 3000, pages: 150, custom: 45, usual: 45 * time.Minute, faster: 45 * time.Minute},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := core.ReleaseFeed{ID: "f", DailyLimit: c.daily, DailyFeedLimit: c.pages, UnlimitedDailyLimit: c.unlimited}
			budgets := config.Availability{Effort: "normal", PollMinutes: 30}
			if c.custom > 0 {
				budgets.Effort, budgets.PollMinutes, budgets.FeedRequests = "custom", c.custom, 400
			}
			st := feedState{lastNew: now.Unix()}
			if got := headPollInterval(f, budgets, st, now); got != c.usual {
				t.Errorf("read every %v, want %v", got, c.usual)
			}
			st.onePage = true
			if got := headPollInterval(f, budgets, st, now); got != c.faster {
				t.Errorf("read every %v after it lost something, want %v", got, c.faster)
			}
		})
	}
}

// A busy indexer without older pages: after the first loss nothing is missed any more,
// within the same number of requests, and two servers on one database ask no more.
func TestABusyFeedWithoutOlderPagesMissesNothing(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC))
	f := newPostingFeed(x.now, 3, 6000)
	f.now, f.nothingBehind, f.source = func() time.Time { return x.now }, true, x.FeedSources()[0]
	f.source.DailyLimit, f.source.DailyFeedLimit = 3000, 150
	x.svc.d.Feeds = f
	second := x.secondServer()
	for ; x.now.Before(x.at("2026-12-14")); x.now = x.now.Add(5 * time.Minute) {
		for _, s := range []*Service{x.svc, second} {
			if err := s.Cycle(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
	}
	missed := map[string]int{}
	for i, at := range f.posted {
		if at.Before(x.now.Add(-time.Hour)) && !at.Before(x.at("2026-12-11")) && !f.got[i] {
			missed[at.Format("02")]++
		}
	}
	t.Logf("requests %v, missed %v", f.asked, missed)
	if missed["12"]+missed["13"] != 0 {
		t.Errorf("missed after the first day: %v", missed)
	}
	for day, n := range f.asked {
		if n > 150 {
			t.Errorf("%s: %d requests, want at most 150", day, n)
		}
	}
}

// What such an indexer has lost is searched for, films and episodes, each a few times.
func TestWhatAFeedWithoutOlderPagesLostIsSearchedFor(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 12, 11, 4, 0, 0, 0, time.UTC))
	x.skipping(nil)
	x.newestOnly, x.nothingBehind = false, true
	x.film(1, "Harbor Lights", "2026-10-25", "2026-12-08")
	x.film(2, "Paper Boats", "2026-10-25", "2026-12-08")
	x.series(1, "Copper Field", "2026-12-11")
	x.series(2, "Empty Reef", "2026-12-11")
	x.post("Unheard.Quarry.S01E01.1080p.WEB.H264-QUAY")
	x.until("2026-12-11 10:00")
	x.post("Harbor.Lights.2026.1080p.WEB.H264-QUAY")
	x.post("Paper.Boats.2026.1080p.HDTS.x264-QUAY")
	x.post("Copper.Field.S02E01.1080p.WEB.H264-QUAY")
	for range 18 { // the indexer is busy all the time
		x.flood()
		x.until(x.now.Add(4 * time.Hour).Format("2006-01-02 15:04"))
	}
	x.wantFilm(1, true, "a search has found its copy")
	x.wantFilm(2, false, "only a recording from a cinema was found")
	x.want(1, 1, true, "a search has found its copy")
	x.want(2, 1, false, "nobody has a copy")
	each := map[string]int{}
	for _, req := range x.searches {
		each[req.Title]++
	}
	t.Logf("searches %v", each)
	for title, n := range each {
		if n > 6 {
			t.Errorf("%s: searched for %d times", title, n)
		}
	}
}
