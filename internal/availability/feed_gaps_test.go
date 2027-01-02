package availability

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/logredact"
)

// skipping turns the server's only indexer into one that has no older pages than its
// newest and posts more at once than fits on it. Its search knows everything.
func (x *episodeServer) skipping(answer func() error) {
	x.searchOnly(answer)
	x.unfed, x.newestOnly = false, true
}

func (x *episodeServer) flood() {
	for range 150 {
		x.post(fmt.Sprintf("Unheard.Quarry.S01E%d.1080p.WEB.H264-QUAY", 100+len(x.posts)))
	}
}

// The only real copy of an episode was posted between two looks at a feed, and more
// after it than the feed shows. Nobody tells about it, so it is searched for.
func TestAnEpisodeWhoseCopyAFeedHasSkippedIsSearchedFor(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 12, 11, 4, 0, 0, 0, time.UTC))
	usedUp := false
	x.skipping(func() error {
		if usedUp {
			return core.ErrBudgetExhausted
		}
		return nil
	})
	x.series(1, "Copper Field", "2026-12-11")
	x.series(2, "Empty Reef", "2026-12-11")
	x.series(3, "Late Orchard", "2026-12-13")
	x.series(4, "Whole Orchard", "2026-12-12")
	x.watches(4)
	x.post("Unheard.Quarry.S01E01.1080p.WEB.H264-QUAY")
	x.until("2026-12-12 01:00")
	if len(x.searches) != 0 {
		t.Fatalf("searched although the feed has told everything: %+v", x.searches)
	}
	x.post("Copper.Field.S02E01.1080p.WEB.H264-QUAY")
	x.post("Whole.Orchard.S02E01.1080p.WEB.H264-QUAY")
	x.flood()
	x.until("2026-12-12 04:00")
	x.want(1, 1, false, "its day isn't over")
	x.until("2026-12-12 05:30")
	x.want(1, 1, true, "the feed has skipped its copy, and a search has found it")
	x.want(4, 1, false, "somebody waits for it, and its hour is still to come")
	x.until("2026-12-12 12:30")
	x.want(4, 1, true, "somebody waits for it, and it is searched for on its day")
	x.until("2026-12-13 23:00")
	x.want(2, 1, false, "nobody has a copy, and on a server with a feed the date alone shows nothing")
	// No search is left on the day it could be found.
	x.post("Late.Orchard.S02E01.1080p.WEB.H264-QUAY")
	x.flood()
	usedUp = true
	x.until("2026-12-14 23:50")
	x.want(3, 1, false, "no search is left today")
	usedUp = false
	x.until("2026-12-15 01:30")
	x.want(3, 1, true, "searched for as soon as that is allowed again")
}

// Nobody has a copy of any episode, the feed skips something every few hours, and a
// hundred series are running. Each episode is searched for a few times and then no more.
func TestWhatNobodyHasIsSearchedForAFewTimes(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 12, 11, 4, 0, 0, 0, time.UTC))
	x.limit = 10000 // the number of searches isn't what stops it
	x.skipping(nil)
	const running = 100
	start := x.now
	for id := int64(1); id <= running; id++ {
		var days []string
		for week := range 2 {
			days = append(days, start.AddDate(0, 0, int(id%7)+7*week+1).Format(time.DateOnly))
		}
		x.series(id, seriesName(id), days...)
		if id%2 == 0 {
			x.watches(id)
		}
	}
	x.post("Unheard.Quarry.S01E01.1080p.WEB.H264-QUAY")
	x.until("2026-12-11 04:30")
	made := map[string]int{}
	for day := range 9 {
		for range 4 {
			x.flood()
			before := len(x.searches)
			x.until(x.now.Add(6 * time.Hour).Format("2006-01-02 15:04"))
			made[fmt.Sprint("day ", day+1)] += len(x.searches) - before
		}
	}
	each := map[string]int{}
	most := 0
	for _, req := range x.searches {
		key := fmt.Sprint(req.IDs.TMDB, " ", req.Episode)
		each[key]++
		most = max(most, each[key])
	}
	t.Logf("searches a day: %v; most for one episode: %d", made, most)
	if most > 6 {
		t.Errorf("searched %d times for one episode", most)
	}
	for day, n := range made {
		if n > running {
			t.Errorf("%s: %d searches for %d running series", day, n, running)
		}
	}
}

// postingFeed is an indexer that posts all day, more in the evening.
type postingFeed struct {
	source   core.ReleaseFeed
	now      func() time.Time
	posted   []time.Time // oldest first
	got      map[int]bool
	asked    map[string]int // by day
	shifts   int            // so many places its older pages move with every request
	lastPage int            // beyond this offset it gives the same page again
	// nothingBehind gives nothing behind the newest page.
	nothingBehind bool
}

func newPostingFeed(start time.Time, days, perDay int) *postingFeed {
	f := &postingFeed{got: map[int]bool{}, asked: map[string]int{}}
	owed := 0.0
	for at := start.AddDate(0, 0, -2); at.Before(start.AddDate(0, 0, days)); at = at.Add(time.Minute) {
		hour := float64(at.Hour()) + float64(at.Minute())/60
		for owed += float64(perDay) / 1440 * (1 + 0.7*math.Sin((hour-13)/12*math.Pi)); owed >= 1; owed-- {
			f.posted = append(f.posted, at)
		}
	}
	return f
}

func (f *postingFeed) FeedSources() []core.ReleaseFeed { return []core.ReleaseFeed{f.source} }

func (f *postingFeed) Recent(ctx context.Context, id string, offset, limit int) ([]core.Release, error) {
	if err := core.SpendBackground(core.WithIndexerPurpose(ctx, core.IndexerPurposeFeed), "hit", id, 1); err != nil {
		return nil, err
	}
	day := f.now().Format(time.DateOnly)
	f.asked[day]++
	if offset > 0 && f.shifts > 0 {
		offset = max(0, offset+(f.asked[day]%3-1)*f.shifts)
	}
	if f.nothingBehind && offset > 0 {
		return nil, nil
	}
	if f.lastPage > 0 {
		offset = min(offset, f.lastPage)
	}
	newest := sort.Search(len(f.posted), func(i int) bool { return f.posted[i].After(f.now()) }) - 1
	var out []core.Release
	for i := newest - offset; i >= 0 && len(out) < limit; i-- {
		f.got[i] = true
		out = append(out, core.Release{ID: fmt.Sprintf("r%d", i), Name: "Unheard.Quarry", Indexer: "Fake", PubDate: f.posted[i]})
	}
	return out, nil
}

// A gap is filled within two days or given up, whatever an indexer does, and what is
// asked of it for that has an end.
func TestAGapInAFeedHasAnEnd(t *testing.T) {
	for _, c := range []struct {
		name             string
		perDay, days     int
		limit            int           // of requests a day, zero for unlimited
		away             time.Duration // the server is off for so long on the second day
		shifts, lastPage int
		asked            int // at most, on every day but the first after the pause
		all              bool
	}{
		{name: "as many as it may be asked for", perDay: 6000, days: 6, limit: 2000, asked: 100, all: true},
		{name: "more than it may be asked for", perDay: 4000, days: 10, limit: 1000, asked: 50},
		{name: "far more", perDay: 9000, days: 8, limit: 1000, asked: 50},
		{name: "a day off", perDay: 6000, days: 5, away: 24 * time.Hour, asked: 500, all: true},
		{name: "no older pages beyond an offset", perDay: 6000, days: 5, away: 24 * time.Hour, lastPage: 1000, asked: 500},
		{name: "pages that shift", perDay: 6000, days: 5, away: 24 * time.Hour, shifts: 90, asked: 500},
		{name: "a very large one", perDay: 40000, days: 3, asked: 500, all: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := setup(t)
			start := time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)
			x.now, x.c.Availability.CatchUp, x.c.Availability.Verify = start, false, false
			x.c.Availability.Effort, x.c.Availability.PollMinutes, x.c.Availability.MaxPages = "normal", 30, 8
			x.c.Availability.FeedRequests = max(100, c.limit/10)
			f := newPostingFeed(start, c.days, c.perDay)
			f.now, f.shifts, f.lastPage, f.source = func() time.Time { return x.now }, c.shifts, c.lastPage, x.f.sources[0]
			f.source.UnlimitedDailyLimit = c.limit == 0
			f.source.DailyLimit, f.source.DailyFeedLimit = c.limit, cmp.Or(c.limit/20, 500)
			x.s.d.Feeds = f
			current, longest := start, time.Duration(0)
			for ; x.now.Before(start.AddDate(0, 0, c.days)); x.now = x.now.Add(5 * time.Minute) {
				if off := x.now.Sub(start) - 26*time.Hour; off >= 0 && off < c.away {
					current = x.now
					continue
				}
				if err := x.s.Cycle(t.Context()); err != nil {
					t.Fatal(err)
				}
				var gap int
				if err := x.s.db.QueryRow(`SELECT gap FROM availability_feeds`).Scan(&gap); err != nil {
					t.Fatal(err)
				}
				if gap == 0 {
					current = x.now
				}
				longest = max(longest, x.now.Sub(current))
			}
			missed := 0
			for i, at := range f.posted {
				if !at.Before(start) && at.Before(x.now.AddDate(0, 0, -1)) && !f.got[i] {
					missed++
				}
			}
			t.Logf("requests %v, %d missed, a gap was open for %v at most", f.asked, missed, longest)
			// A gap that has had its time ends with the next poll.
			if longest > feedGapEnd+time.Hour {
				t.Errorf("a gap was open for %v", longest)
			}
			if c.all && missed != 0 {
				t.Errorf("%d releases were never seen", missed)
			}
			back := start.Add(26*time.Hour + c.away).Format(time.DateOnly)
			for day, n := range f.asked {
				if n > c.asked && !(c.away > 0 && day == back && c.limit > 0) {
					t.Errorf("%s: %d requests, want at most %d", day, n, c.asked)
				}
			}
		})
	}
}

// wobblingFeed gives the same releases for every offset, a few of them more or less
// with each request, so that the newest isn't always among them.
type wobblingFeed struct {
	*movingFeed
	failing bool
	asked   int
}

func (f *wobblingFeed) Recent(_ context.Context, _ string, _, limit int) ([]core.Release, error) {
	f.asked++
	if f.failing {
		return nil, core.ErrSourceUnavailable
	}
	from := f.asked * 3 % 10
	return append([]core.Release(nil), f.items[from:from+limit]...), nil
}

// Servers have walked through such a feed for days, one of them up to place 4,435,760.
// They come out of it as soon as they have this version.
func TestAWalkThatNeverEndedEndsAtOnce(t *testing.T) {
	for _, c := range []struct {
		name          string
		offset, front int
		size          int
		started       time.Duration
		history       bool
		pages, looks  int // a round, and the rounds it may take
	}{
		{"for ten days, two gaps", 82_473, 158_424, 100, 10 * 24 * time.Hour, false, 8, 1},
		{"for ten days, small pages", 1_997, 4_435_111, 50, 10 * 24 * time.Hour, false, 8, 1},
		{"since a moment ago", 1_997, 4_435_111, 50, time.Minute, false, 8, 1},
		{"through what was posted before", 82_473, 0, 100, 10 * 24 * time.Hour, true, 8, 1},
		{"a page a round, for ten days", 1_997, 4_435_111, 50, 10 * 24 * time.Hour, false, 1, 1},
		{"a page a round, since a moment ago", 1_997, 4_435_111, 50, time.Minute, false, 1, 4},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := setup(t)
			x.c.Availability.Verify, x.c.Availability.CatchUp = false, c.history
			x.c.Availability.Effort, x.c.Availability.PollMinutes, x.c.Availability.MaxPages = "normal", 30, c.pages
			f := &wobblingFeed{movingFeed: &movingFeed{sources: x.f.sources, items: feedItems(0, 120)}}
			f.sources[0].UnlimitedDailyLimit, f.sources[0].PageMax = true, c.size
			x.s.d.Feeds = f
			if err := x.s.Cycle(t.Context()); err != nil {
				t.Fatal(err)
			}
			target, bridge, front := "gone", "gone, too", "r20"
			if c.history {
				target, bridge, front = bootstrapTarget, "", ""
			}
			if _, err := x.s.db.Exec(`UPDATE availability_feeds SET gap=1,anchor='r999',catchup_target=?,catchup_bridge=?,catchup_tail='r30',catchup_offset=?,catchup_front_tail=?,catchup_front_offset=?,catchup_started=?`,
				target, bridge, c.offset, front, c.front, x.now.Add(-c.started).Unix()); err != nil {
				t.Fatal(err)
			}
			state := func() feedCheckpoint {
				t.Helper()
				got, err := x.s.checkpoint(t.Context(), f.sources[0])
				if err != nil {
					t.Fatal(err)
				}
				return got
			}
			f.asked = 0
			for range c.looks {
				x.now = x.now.Add(time.Minute)
				if err := x.s.Cycle(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			if got := state(); got.target != "" || f.asked > 4 {
				t.Errorf("after the first look: %d requests, %+v", f.asked, got)
			}
			f.asked = 0
			for range 24 * 60 {
				x.now = x.now.Add(time.Minute)
				if err := x.s.Cycle(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			if f.asked > 48*4 {
				t.Errorf("%d requests in the day after", f.asked)
			}
			// It doesn't answer at all, and a gap is open.
			if _, err := x.s.db.Exec(`UPDATE availability_feeds SET gap=1,catchup_target='gone',catchup_started=?`, x.now.Unix()); err != nil {
				t.Fatal(err)
			}
			f.failing, f.asked = true, 0
			for range 24 * 60 {
				x.now = x.now.Add(time.Minute)
				if err := x.s.Cycle(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			if f.asked > 50 {
				t.Errorf("a feed that doesn't answer is asked %d times a day", f.asked)
			}
		})
	}
}

// The owner has set one page a round. A gap is filled page by page then, and nothing is
// given up or searched for.
func TestAGapIsFilledWithOnePageARound(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 12, 11, 4, 0, 0, 0, time.UTC))
	x.cfg.Availability.Effort, x.cfg.Availability.PollMinutes, x.cfg.Availability.MaxPages, x.cfg.Availability.FeedRequests = "custom", 30, 1, 400
	x.searchOnly(nil)
	x.unfed = false
	x.series(1, "Copper Field", "2026-12-11")
	x.post("Unheard.Quarry.S01E01.1080p.WEB.H264-QUAY")
	x.until("2026-12-12 05:30")
	x.post("Copper.Field.S02E01.1080p.WEB.H264-QUAY")
	x.flood()
	x.flood()
	for range 45 {
		x.now = x.now.Add(time.Minute)
		if err := x.svc.Cycle(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	x.want(1, 1, true, "the feed has told of its copy")
	var gap, items int
	var message string
	if err := x.svc.db.QueryRowContext(t.Context(), `SELECT gap,message,(SELECT COUNT(*) FROM availability_feed_items) FROM availability_feeds`).Scan(&gap, &message, &items); err != nil ||
		gap != 0 || message == feedGaveUp || message == feedSearched || items != len(x.posts) {
		t.Errorf("gap %d, %q, %d of %d releases: %v", gap, message, items, len(x.posts), err)
	}
	if skipped := readStamp(t.Context(), x.svc.db, feedSkippedKey+string(core.TypeEpisode)); !skipped.IsZero() || len(x.searches) != 0 {
		t.Errorf("given up at %v, %d searches", skipped, len(x.searches))
	}
}

// Where a feed had its requests for the day, its state says why its gap waits, and new
// releases are still read.
func TestAFeedThatHadItsRequestsForTheDaySaysSo(t *testing.T) {
	x := setup(t)
	x.now, x.c.Availability.CatchUp, x.c.Availability.Verify = time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC), false, false
	x.c.Availability.Effort = "normal"
	start := x.now
	f := newPostingFeed(start, 3, 40000)
	f.now, f.source = func() time.Time { return x.now }, x.f.sources[0]
	f.source.UnlimitedDailyLimit, f.source.DailyLimit, f.source.DailyFeedLimit = true, 0, 150
	f.source.Name = "Quarry Index"
	var log strings.Builder
	x.s.log = slog.New(slog.NewTextHandler(&log, nil))
	x.s.d.Feeds = f
	run := func(until time.Time) (message string) {
		for ; x.now.Before(until); x.now = x.now.Add(5 * time.Minute) {
			if err := x.s.Cycle(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		if err := x.s.db.QueryRow(`SELECT message FROM availability_feeds`).Scan(&message); err != nil {
			t.Fatal(err)
		}
		return message
	}
	reason := safeReason(core.ErrBudgetExhausted)
	if got := run(start.Add(23*time.Hour + 20*time.Minute)); got != reason {
		t.Errorf("its state says %q, want %q", got, reason)
	}
	late := x.now
	run(x.now.Add(40 * time.Minute))
	if !slices.ContainsFunc(slices.Collect(maps.Keys(f.got)), func(i int) bool { return f.posted[i].After(late) }) {
		t.Error("new releases aren't read any more")
	}
	if said := log.String(); strings.Contains(said, "Quarry") || strings.Count(said, "requests for the day; its gap waits, new releases are still read\" source="+logredact.IndexerRef(f.source.ID)) != 1 {
		t.Errorf("the log names the indexer, or not once by its reference: %s", said)
	}
	if got := f.asked["2026-10-20"]; got > 150 {
		t.Errorf("asked %d times, want at most 150", got)
	}
	if got := run(start.Add(24*time.Hour + 10*time.Minute)); got == reason {
		t.Error("its state still says so on the next day")
	}
}

// The server was off for days, and the feed loses something at the next look as well. What
// was lost while it was off is still searched for.
func TestANewGapDoesntMakeAFeedForgetTheOneBefore(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 12, 11, 4, 0, 0, 0, time.UTC))
	x.skipping(nil)
	x.newestOnly, x.nothingBehind = false, true
	x.series(1, "Copper Field", "2026-12-14")
	x.series(2, "Empty Reef", "2026-12-14")
	x.post("Unheard.Quarry.S01E01.1080p.WEB.H264-QUAY")
	x.until("2026-12-11 10:00")
	x.now = x.at("2026-12-15 20:00") // off all the time
	x.post("Copper.Field.S02E01.1080p.WEB.H264-QUAY")
	x.now = x.at("2026-12-17 10:00")
	for range 8 { // before every look more is posted than the feed shows
		x.flood()
		x.until(x.now.Add(30 * time.Minute).Format("2006-01-02 15:04"))
	}
	x.want(1, 1, true, "lost while the server was off, and a search has found it")
	x.want(2, 1, false, "nobody has a copy")
}

// A feed that loses something at every look has one gap without end. It reaches back two
// weeks at most, and an episode without a copy is searched for a few times all the same.
func TestAFeedThatLosesSomethingAtEveryLookIsntSearchedForForEver(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 12, 11, 4, 0, 0, 0, time.UTC))
	x.skipping(nil)
	x.newestOnly, x.nothingBehind = false, true
	days := make([]string, 20)
	for i := range days {
		days[i] = x.now.AddDate(0, 0, i).Format(time.DateOnly)
	}
	for id := range int64(3) {
		x.series(id+1, seriesName(id+1), days...)
	}
	x.post("Unheard.Quarry.S01E01.1080p.WEB.H264-QUAY")
	x.until("2026-12-11 08:00")
	for range len(days) * 4 {
		x.flood()
		x.until(x.now.Add(6 * time.Hour).Format("2006-01-02 15:04"))
		for _, kind := range []core.MediaType{core.TypeMovie, core.TypeEpisode} {
			from := readStamp(t.Context(), x.svc.db, feedSkippedFromKey+string(kind))
			if from.IsZero() || x.now.Sub(from) > feedGapLongest+24*time.Hour {
				t.Fatalf("%s at %s: the gap begins at %v", kind, x.now, from)
			}
		}
	}
	type asked struct {
		series  string
		episode int // 0 for the whole season
	}
	each := map[asked]int{}
	for _, req := range x.searches {
		each[asked{req.Title, req.Episode}]++
	}
	t.Logf("%d searches in %d days", len(x.searches), len(days))
	for what, n := range each {
		most := 6
		if what.episode == 0 {
			most = 2 * len(days)
		}
		if n > most {
			t.Errorf("%+v: searched for %d times, want at most %d", what, n, most)
		}
	}
}
