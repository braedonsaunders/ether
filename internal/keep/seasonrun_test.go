package keep

import (
	"context"
	"crypto/sha1"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// household has kept shows, a leader's term that gets their episodes, and what it
// asks scripted: the sources, the accounts and the files of a torrent.
type household struct {
	t       *testing.T
	s       *Store
	db      *sql.DB
	clock   *testClock
	seasons *Seasons
	episode map[core.RatingKey]core.ListedEpisode

	// offers is what a search finds, "pack:2* web:1" as in TestNextStep, for an
	// episode; answer how the source takes part.
	offers func(core.ListedEpisode) string
	answer core.SourceAnswer
	// ends is how a send ends, "" for a finished item; files whether a torrent
	// has the episode's.
	ends  func(release string) string
	files func(release string, e core.ListedEpisode) bool
	adds  bool
	known bool

	searches []string // the seasons, as "1/2"
	at       []time.Time
	sent     []string // releases
	reads    []string // the torrents whose files were read for others
	names    map[string]string
}

func newHousehold(t *testing.T) *household {
	t.Helper()
	s, db, clock := newTestStore(t)
	must(db.ExecContext(t.Context(), pinsTable))
	h := &household{t: t, s: s, db: db, clock: clock, episode: map[core.RatingKey]core.ListedEpisode{}, adds: true, known: true, names: map[string]string{},
		offers: func(e core.ListedEpisode) string {
			return fmt.Sprintf("p%d.%d:2* e%d:2", e.Key.Parent().Parent().TMDB(), e.Season, e.Episode)
		},
		ends: func(string) string { return "" }, files: func(string, core.ListedEpisode) bool { return true }}
	h.term()
	return h
}

// term begins a new term of the leader, which knows nothing of the one before.
func (h *household) term() {
	svc := wishes(h.s)
	svc.Season = func(t *core.Title) (int, bool) { return t.Season, true }
	svc.CatalogTitle = func(_ context.Context, key core.RatingKey) (*core.Title, error) {
		e := h.episode[key]
		return &core.Title{Key: key, Type: core.TypeEpisode, IDs: e.IDs, ShowTitle: "Harbour", Season: e.Season, Episode: e.Episode, Released: e.AirDate}, nil
	}
	svc.ReviewSeason = func(ctx context.Context, of []core.KeepSeasonEpisode) (out []core.KeepSeasonReview, _ error) {
		core.NoteSourceAnswer(ctx, h.answer, time.Time{})
		first := h.episode[of[0].Title.Key]
		h.searches = append(h.searches, fmt.Sprint(first.Key.Parent().Parent().TMDB(), "/", first.Season))
		h.at = append(h.at, h.clock.db)
		for _, o := range of {
			e := h.episode[o.Title.Key]
			r := core.KeepReview{Ranked: true}
			for _, name := range strings.Fields(h.offers(e)) {
				name, step, _ := strings.Cut(name, ":")
				var n int
				fmt.Sscan(strings.Trim(step, "*!"), &n)
				content := fmt.Sprintf("%x", sha1.Sum([]byte(name)))
				h.names[content] = name
				rel := core.Release{ID: name, Name: "Harbour.S01E01.1080p.WEB.H264-GRP", InfoHash: content, IndexerID: "ix", Protocol: core.ProtocolTorrent, Size: 9}
				if rel.Info.Seasons = []int{e.Season}; strings.Contains(step, "*") {
					rel.Info.FullSeason, rel.Name = true, fmt.Sprintf("Harbour.S%02d.1080p.WEB.H264-GRP", e.Season)
				}
				r.Eligible, r.Steps = append(r.Eligible, rel), append(r.Steps, n)
			}
			out = append(out, core.KeepSeasonReview{KeepReview: r})
		}
		return out, nil
	}
	h.seasons = &Seasons{Store: h.s, Search: svc.SearchSeasonAuto, Bind: h.bind, AddsOn: func() bool { return h.adds },
		Known:      func(context.Context) (bool, error) { return h.known, nil },
		Searchable: func(context.Context, core.RatingKey) (bool, error) { return true, nil }}
}

// keep keeps a show with seasons of so many episodes, out for long.
func (h *household) keep(show int64, seasons ...int) Keep {
	h.t.Helper()
	for i, n := range seasons {
		for e := 1; e <= n; e++ {
			h.airs(show, i+1, e, day(1).AddDate(i, 0, e))
		}
	}
	k := must(wishes(h.s).KeepShow(h.t.Context(), keeper, core.ShowKey(show), nil))
	h.pass(k)
	return k
}

func (h *household) airs(show int64, season, n int, at time.Time) {
	key := core.EpisodeKey(show, season, n)
	h.episode[key] = core.ListedEpisode{Key: key, Season: season, Episode: n, IDs: core.IDs{TMDB: show*10000 + int64(season*100+n)}, AirDate: at}
}

func (h *household) pass(k Keep) {
	h.t.Helper()
	l := core.EpisodeList{Show: k.TitleKey, Listed: true}
	for _, e := range h.episode {
		if e.Key.Parent().Parent() == k.TitleKey {
			l.Episodes = append(l.Episodes, e)
			if !slices.ContainsFunc(l.Seasons, func(s core.ListedSeason) bool { return s.Season == e.Season }) {
				l.Seasons = append(l.Seasons, core.ListedSeason{Season: e.Season, Whole: true})
			}
		}
	}
	slices.SortFunc(l.Episodes, func(a, b core.ListedEpisode) int { return a.Season*1000 + a.Episode - b.Season*1000 - b.Episode })
	slices.SortFunc(l.Seasons, func(a, b core.ListedSeason) int { return a.Season - b.Season })
	for done := false; !done; {
		var err error
		if _, done, err = h.s.ReconcileShow(h.t.Context(), k.ID, func(context.Context, core.RatingKey) (core.EpisodeList, error) { return l, nil }, 50); err != nil {
			h.t.Fatal(err)
		}
	}
}

// tie binds a keep to the torrent, as its job or a page would.
func (h *household) tie(keep int64, content string) {
	h.t.Helper()
	check(h.t, h.tieIn(h.t.Context(), h.s, keep, content))
}

func (h *household) tieIn(ctx context.Context, s *Store, keep int64, content string) error {
	k := must(s.Get(ctx, keep))
	b := must(s.Bindings(ctx, keep))[0]
	name := fmt.Sprintf("Harbour.S%02d.1080p.WEB.H264-GRP", k.TitleKey.Season())
	if strings.HasPrefix(h.names[content], "e") {
		name = fmt.Sprintf("Harbour.S%02dE%02d.1080p.WEB.H264-GRP", k.TitleKey.Season(), k.TitleKey.Episode())
	}
	hold, err := s.PutHold(ctx, Hold{Protocol: core.ProtocolTorrent, ContentKey: content, VaultKey: "v" + content, Name: name})
	if err != nil {
		return err
	}
	return errors.Join(s.PutRoute(ctx, Route{HoldID: hold.ID, ProviderID: "rd", AccountFP: "a", ItemID: content, Origin: OriginAdded, Status: RoutePresent, SeenAt: h.clock.db}),
		s.Bind(ctx, Binding{KeepID: keep, KeepRevision: k.Revision, TitleKey: k.TitleKey, Revision: b.Revision, HoldID: hold.ID, BoundBy: BoundByAdd, FilePath: "f", BoundAt: h.clock.db}))
}

func (h *household) bind(ctx context.Context, _ int64, content string, keeps []int64) (map[int64]Filled, error) {
	h.reads = append(h.reads, h.names[content])
	out := map[int64]Filled{}
	return out, h.s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
		s := h.s.WithTx(tx)
		vacant := must(s.Vacancies(ctx, keeps))
		for _, id := range keeps {
			v, ok := vacant[id]
			switch {
			case !ok:
				out[id] = FilledSkipped
			case !h.files(h.names[content], h.episode[v.TitleKey]):
				out[id] = FilledAbsent
			default:
				if err := h.tieIn(ctx, s, id, content); err != nil {
					return err
				}
				out[id] = FilledBound
			}
		}
		return nil
	})
}

// jobs has the runner work off the leads. It returns how many there were.
func (h *household) jobs() (n int) {
	h.t.Helper()
	ctx := h.t.Context()
	for _, j := range must(h.s.DueJobs(ctx, 100)) {
		if j.Kind != JobSeason {
			continue
		}
		n++
		p, _ := ParsePick(j.ResumeRelease)
		name := h.names[p.Content]
		k := must(h.s.Get(ctx, j.KeepID))
		end := ""
		if _, _, err := h.s.TorrentHold(ctx, p.Content); errors.Is(err, ErrNotFound) {
			if end = h.ends(name); end != AttemptUnfit {
				h.sent = append(h.sent, name)
				j.Adds++
			}
		}
		if end == "" && !h.files(name, h.episode[k.TitleKey]) {
			end = AttemptNoFile
		}
		if end == "" {
			j.Status, j.Outcome = JobDone, JobNone
			must(h.s.UpdateJob(ctx, j))
			h.tie(j.KeepID, p.Content)
			check(h.t, h.s.AskShow(ctx, j.KeepID))
			continue
		}
		a := Attempt{ReleaseID: p.Release, Content: p.Content, Outcome: end}
		if end == attemptStalled {
			a.Account = "a"
		}
		j.Attempts = append(j.Attempts, a)
		j.EndSeason(EndOf(a, "", h.clock.db))
		must(h.s.UpdateJob(ctx, j))
	}
	return n
}

// work does all that can be done at this time and says how long the seasons wait.
func (h *household) work() time.Duration {
	h.t.Helper()
	for range 20000 {
		did, wait, err := h.seasons.Next(h.t.Context())
		if err != nil {
			h.t.Fatal(err)
		}
		if !did && h.jobs() == 0 {
			return wait
		}
	}
	h.t.Fatal("no end")
	return 0
}

// days goes on for a while, waking only when the seasons say so and for the
// passes of the shows, one a day.
func (h *household) days(n int, shows ...Keep) {
	h.t.Helper()
	end := h.clock.db.Add(time.Duration(n) * 24 * time.Hour)
	pass := h.clock.db.Add(24 * time.Hour)
	for {
		at := pass
		if wait := h.work(); wait > 0 && h.clock.db.Add(wait).Before(at) {
			at = h.clock.db.Add(wait)
		}
		if !at.Before(end) {
			h.clock.db, h.clock.t = end, end
			return
		}
		h.clock.db, h.clock.t = at, at
		if at.Equal(pass) {
			pass = pass.Add(24 * time.Hour)
			for _, k := range shows {
				h.pass(k)
			}
		}
	}
}

// missing are how many of a show's kept episodes have no copy.
func (h *household) missing() (n int) {
	h.t.Helper()
	check(h.t, h.db.QueryRowContext(h.t.Context(), `SELECT COUNT(*) FROM keep_bindings b JOIN keep_titles k ON k.id=b.keep_id WHERE k.scope='title' AND b.hold_id IS NULL`).Scan(&n))
	return n
}

func (h *household) waits(show int64, season int) string {
	h.t.Helper()
	return must(h.s.readSeason(h.t.Context(), seasonKey{core.ShowKey(show), season})).waits
}

func (h *household) want(name string, searches int, sent []string, reads int, missing int) {
	h.t.Helper()
	if len(h.searches) != searches || !slices.Equal(h.sent, sent) || len(h.reads) != reads || h.missing() != missing {
		h.t.Errorf("%s: %d searches %v, sent %v, read %v, %d missing; want %d, %v, %d, %d", name, len(h.searches), h.searches, h.sent, h.reads, h.missing(), searches, sent, reads, missing)
	}
}

// A season without a copy and a good pack: one search, one send, one reading.
func TestSeasonsWhole(t *testing.T) {
	h := newHousehold(t)
	k := h.keep(1, 24)
	if wait := h.work(); wait != 0 {
		t.Errorf("waits %s", wait)
	}
	h.want("whole", 1, []string{"p1.1"}, 1, 0)
	h.days(30, k)
	h.want("a month later", 1, []string{"p1.1"}, 1, 0)
}

// Whatever becomes of a send, on its own, with a new leader at each step, and
// with the show stopped and kept again after it, no release is sent twice while
// its end counts, and it goes on with the next one, a few times.
func TestSeasonsEveryEnd(t *testing.T) {
	for _, end := range []struct {
		name, end string
		again     bool // the same release may be sent once its time is over
	}{
		{"refused", "refused", false}, {"dead", attemptFailed, false}, {"stalled", attemptStalled, true}, {"never arrived", "not-arrived", false},
		{"lost", unconfirmedMiss, true}, {"without the lead's file", AttemptNoFile, true}, {"unfit", AttemptUnfit, false},
	} {
		for _, then := range []string{"goes on", "new leader", "stopped and kept again"} {
			t.Run(end.name+", "+then, func(t *testing.T) {
				h := newHousehold(t)
				h.offers = func(e core.ListedEpisode) string { return "a:3* b:3* c:3* good:2*" }
				h.ends = func(release string) string {
					if release == "good" {
						return ""
					}
					return end.end
				}
				k := h.keep(1, 6)
				for range 40 {
					did, _, err := h.seasons.Next(t.Context())
					check(t, err)
					if n := h.jobs(); n > 0 && then == "stopped and kept again" && len(h.sent) < 3 {
						must(wishes(h.s).UnkeepShow(t.Context(), keeper, k.TitleKey))
						h.pass(k)
						k = h.keep(1)
					} else if !did && n == 0 {
						break
					}
					if then == "new leader" {
						h.term()
					}
				}
				h.days(5, k)
				for i, r := range h.sent {
					if slices.Contains(h.sent[:i], r) && !(end.end == AttemptNoFile || then == "stopped and kept again") {
						t.Errorf("%s was sent again: %v", r, h.sent)
					}
				}
				if len(h.sent) > seasonSends || h.missing() != 0 || !slices.Contains(h.sent, "good") {
					t.Errorf("sent %v, %d missing", h.sent, h.missing())
				}
			})
		}
	}
}

// Cut before or after any commit, and gone on with by a new leader: the same
// releases are sent, and the same is there in the end.
func TestSeasonsCutAnywhere(t *testing.T) {
	cut := errors.New("cut")
	run := func(cutAt int, after bool) (h *household, commits int) {
		h = newHousehold(t)
		h.offers = func(e core.ListedEpisode) string {
			if e.Episode == 5 {
				return fmt.Sprintf("bad:3* p:2* e%d:2", e.Episode)
			}
			return "bad:3* p:2*"
		}
		h.ends = func(release string) string {
			if release == "bad" {
				return "refused"
			}
			return ""
		}
		h.files = func(release string, e core.ListedEpisode) bool { return release != "p" || e.Episode != 5 }
		h.keep(1, 5)
		for range 200 {
			h.s.commit = func(tx *sql.Tx) error {
				if commits++; commits != cutAt {
					return tx.Commit()
				}
				if after {
					check(t, tx.Commit())
				} else {
					check(t, tx.Rollback())
				}
				return cut
			}
			h.term()
			did, _, err := h.seasons.Next(t.Context())
			h.s.commit = nil
			if err != nil && !errors.Is(err, cut) && !strings.Contains(err.Error(), cut.Error()) {
				t.Fatalf("cut %d: %v", cutAt, err)
			}
			if did || err != nil {
				continue
			}
			if h.jobs() > 0 {
				continue
			}
			if h.missing() == 0 {
				return h, commits
			}
			at := h.clock.db.Add(seasonPace)
			h.clock.db, h.clock.t = at, at
		}
		return h, commits
	}
	want, commits := run(0, false)
	want.want("not cut", 1, []string{"bad", "p", "e5"}, 1, 0)
	if commits < 10 {
		t.Fatalf("only %d commits", commits)
	}
	for at := 1; at <= commits; at++ {
		for _, after := range []bool{false, true} {
			h, _ := run(at, after)
			if !slices.Equal(h.sent, want.sent) || h.missing() != 0 || len(h.searches) > 2 {
				t.Errorf("cut at commit %d (after it: %t): sent %v, %d searches, %d missing", at, after, h.sent, len(h.searches), h.missing())
			}
		}
	}
}

// A season stops after ten sends, and goes on when an episode comes out.
func TestSeasonsSendLimit(t *testing.T) {
	h := newHousehold(t)
	h.offers = func(core.ListedEpisode) string {
		var out []string
		for i := range 30 {
			out = append(out, fmt.Sprintf("r%d:1*", i))
		}
		return strings.Join(out, " ")
	}
	h.ends = func(string) string { return "refused" }
	k := h.keep(1, 3)
	h.days(2, k)
	if len(h.sent) != seasonSends || h.waits(1, 1) != SeasonWaitsSends {
		t.Fatalf("sent %v, waits for %q", h.sent, h.waits(1, 1))
	}
	h.airs(1, 1, 4, h.clock.db.Add(time.Hour))
	h.pass(k)
	h.days(2, k)
	if len(h.sent) != 2*seasonSends || h.sent[10] != "r10" {
		t.Errorf("then sent %v", h.sent)
	}
}

// A release that is nothing for three episodes is tried no more, and an episode
// that no pack has gets its single.
func TestSeasonsThreeLeads(t *testing.T) {
	h := newHousehold(t)
	h.offers = func(e core.ListedEpisode) string { return fmt.Sprintf("odd:2* e%d:2", e.Episode) }
	h.ends = func(release string) string {
		if release == "odd" {
			return AttemptUnfit
		}
		return ""
	}
	h.keep(1, 6)
	h.work()
	leads := 0
	check(t, h.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM keep_jobs WHERE status='failed'`).Scan(&leads))
	if leads != releaseLeads || len(h.sent) != 6 || h.missing() != 0 {
		t.Errorf("%d leads for it, sent %v, %d missing", leads, h.sent, h.missing())
	}
}

// A hundred shows: at most five leads at once, a search every two minutes, first
// for what came out lately, then one season of each show in turn, and no turn
// for nothing.
func TestSeasonsManyShows(t *testing.T) {
	h := newHousehold(t)
	const shows = 100
	for n := int64(1); n <= shows; n++ {
		h.keep(n, 2, 2)
	}
	h.airs(50, 1, 3, h.clock.db.Add(-48*time.Hour))
	h.pass(must(h.s.Find(t.Context(), core.ShowKey(50), ScopeShow, AutoSlot)))
	most := 0
	for range 20000 {
		did, wait, err := h.seasons.Next(t.Context())
		check(t, err)
		active := 0
		check(t, h.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM keep_jobs WHERE status='queued'`).Scan(&active))
		most = max(most, active)
		if did {
			continue
		}
		if h.jobs() > 0 {
			continue
		}
		if h.missing() == 0 {
			break
		}
		if wait <= 0 {
			t.Fatalf("nothing to wait for with %d missing", h.missing())
		}
		at := h.clock.db.Add(wait)
		h.clock.db, h.clock.t = at, at
	}
	if h.missing() != 0 || len(h.searches) != 2*shows || len(h.sent) != 2*shows || most > seasonLeads {
		t.Fatalf("%d missing after %d searches, %d sent, at most %d at once", h.missing(), len(h.searches), len(h.sent), most)
	}
	if h.searches[0] != "50/1" {
		t.Errorf("first %s", h.searches[0])
	}
	seen := map[string]bool{}
	for i, s := range h.searches {
		show, _, _ := strings.Cut(s, "/")
		if i > 0 && h.at[i].Sub(h.at[i-1]) < seasonPace {
			t.Errorf("search %d after %s", i, h.at[i].Sub(h.at[i-1]))
		}
		if i < shows && seen[show] {
			t.Errorf("show %s has its second turn at %d", show, i)
		}
		seen[show] = true
	}
}

// A new source has the seasons searched again that found nothing often enough, or
// could ask nobody.
func TestSeasonsNewSource(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer core.SourceAnswer
		waits  string
	}{{"nothing found", core.SourceAnswered, SeasonWaitsRelease}, {"nobody to ask", core.SourceRefused, SeasonWaitsNoSource}} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHousehold(t)
			found := h.offers
			h.offers, h.answer = func(core.ListedEpisode) string { return "" }, tc.answer
			k := h.keep(1, 3)
			if tc.waits == SeasonWaitsRelease {
				h.days(60, k)
			} else {
				h.work()
			}
			n := len(h.searches)
			if h.waits(1, 1) != tc.waits || n == 0 {
				t.Fatalf("waits for %q after %d searches", h.waits(1, 1), n)
			}
			h.clock.db = h.clock.db.Add(seasonPace)
			h.clock.t = h.clock.db
			h.work()
			if len(h.searches) != n {
				t.Fatalf("%d more searches without a new source", len(h.searches)-n)
			}
			h.offers, h.answer = found, core.SourceAnswered
			h.seasons.SourceAdded()
			h.work()
			if len(h.searches) != n+1 || h.missing() != 0 {
				t.Errorf("%d more searches, %d missing, waits for %q", len(h.searches)-n, h.missing(), h.waits(1, 1))
			}
		})
	}
}

// With 250 shows that want something the job of a film that is pressed comes
// before theirs.
func TestSeasonsFilmFirst(t *testing.T) {
	h := newHousehold(t)
	h.offers = func(e core.ListedEpisode) string {
		return fmt.Sprintf("e%d.%d:1", e.Key.Parent().Parent().TMDB(), e.Episode)
	}
	for n := int64(1); n <= 250; n++ {
		h.keep(n, 6)
	}
	for did := true; did; {
		var err error
		did, _, err = h.seasons.Next(t.Context())
		check(t, err)
	}
	if n := len(must(h.s.DueJobs(t.Context(), 100))); n != seasonLeads {
		t.Fatalf("%d leads", n)
	}
	h.clock.db = h.clock.db.Add(time.Second)
	h.clock.t = h.clock.db
	must(wishes(h.s).Keep(t.Context(), owner2, core.MovieKey(7)))
	if j := must(h.s.DueJobs(t.Context(), 1)); len(j) != 1 || j[0].TitleKey != core.MovieKey(7) {
		t.Errorf("first %+v", j)
	}
}

// Singles of one season do not take every lead while others wait.
func TestSeasonsShareLeads(t *testing.T) {
	h := newHousehold(t)
	h.offers = func(e core.ListedEpisode) string {
		return fmt.Sprintf("e%d.%d:1", e.Key.Parent().Parent().TMDB(), e.Episode)
	}
	for n := int64(1); n <= 3; n++ {
		h.keep(n, 9)
	}
	h.ends = func(string) string { t.Fatal("no job is run"); return "" }
	for range 3 {
		for did := true; did; {
			var err error
			did, _, err = h.seasons.Next(t.Context())
			check(t, err)
		}
		at := h.clock.db.Add(seasonPace)
		h.clock.db, h.clock.t = at, at
	}
	// The first season that was searched took its leads before the others were:
	// as they end, the slots go round.
	h.ends = func(string) string { return "" }
	h.work()
	h.sent = nil
	for range 3 {
		at := h.clock.db.Add(seasonPace)
		h.clock.db, h.clock.t = at, at
		h.work()
	}
	if h.missing() != 0 {
		t.Errorf("%d missing, waits %q %q %q", h.missing(), h.waits(1, 1), h.waits(2, 1), h.waits(3, 1))
	}
}

// Once no account takes anything the household stops sending: one season finds
// that out, the others wait, until the accounts are changed.
func TestSeasonsNoAccount(t *testing.T) {
	h := newHousehold(t)
	full := true
	h.ends = func(string) string {
		if full {
			return "account-full"
		}
		return ""
	}
	for n := int64(1); n <= 10; n++ {
		h.keep(n, 3)
	}
	h.days(1)
	if n := len(h.sent); n < 2 || n > 40 {
		t.Errorf("sent %d in a day", n)
	}
	n := len(h.sent)
	full = false
	h.seasons.AccountsChanged()
	h.work()
	if len(h.sent) != n+10 || h.missing() != 0 {
		var waits []string
		for n := int64(1); n <= 10; n++ {
			waits = append(waits, h.waits(n, 1))
		}
		t.Errorf("then %d, %d missing, waits %q", len(h.sent)-n, h.missing(), waits)
	}
}

// With adds off a season is bound to what is held, and nothing is searched or
// sent. Once they are on it goes on by itself.
func TestSeasonsAddsOff(t *testing.T) {
	h := newHousehold(t)
	h.adds = false
	h.keep(1, 4)
	h.names[hashA] = "mine"
	h.tie(must(h.s.Find(t.Context(), core.EpisodeKey(1, 1, 1), ScopeTitle, AutoSlot)).ID, hashA)
	check(t, h.s.AskShow(t.Context(), must(h.s.Find(t.Context(), core.EpisodeKey(1, 1, 1), ScopeTitle, AutoSlot)).ID))
	h.files = func(release string, e core.ListedEpisode) bool { return release != "mine" || e.Episode < 4 }
	h.work()
	h.want("off", 0, nil, 1, 1)
	if h.waits(1, 1) != SeasonWaitsAddsOff {
		t.Errorf("waits for %q", h.waits(1, 1))
	}
	h.adds = true
	h.work()
	h.want("on", 1, []string{"p1.1"}, 1, 0)
}

// While an older server is there nothing is done, and what is due stays so.
func TestSeasonsOlderServer(t *testing.T) {
	h := newHousehold(t)
	h.known = false
	h.keep(1, 4)
	if wait := h.work(); wait != knownRetry {
		t.Errorf("waits %s", wait)
	}
	h.want("beside it", 0, nil, 0, 4)
	h.known = true
	h.work()
	h.want("then", 1, []string{"p1.1"}, 1, 0)
}

// What a person starts in between is theirs: an episode with a person's job is
// left alone, one with a lead becomes the person's, and what was sent is not sent
// again.
func TestSeasonsPersonBetween(t *testing.T) {
	h := newHousehold(t)
	k := h.keep(1, 3)
	for len(must(h.s.DueJobs(t.Context(), 9))) == 0 {
		did, _, err := h.seasons.Next(t.Context())
		check(t, err)
		if !did {
			t.Fatal("no lead")
		}
	}
	for n := 1; n <= 2; n++ {
		must(wishes(h.s).Keep(t.Context(), owner2, core.EpisodeKey(1, 1, n)))
	}
	h.work()
	if len(h.sent) != 1 || h.missing() != 2 {
		t.Errorf("sent %v, %d missing", h.sent, h.missing())
	}
	for _, n := range []int{1, 2} {
		j := must(h.s.Jobs(t.Context(), must(h.s.Find(t.Context(), core.EpisodeKey(1, 1, n), ScopeTitle, AutoSlot)).ID))
		if len(j) != 1 || j[0].Kind != JobAdd {
			t.Errorf("episode %d has %+v", n, j)
		}
	}
	_ = k
}

var owner2 = Principal{ID: 2, Owner: true}

// A server that leads no more writes nothing.
func TestSeasonsFormerLeader(t *testing.T) {
	h := newHousehold(t)
	h.keep(1, 3)
	must(h.db.ExecContext(t.Context(), `INSERT INTO cluster_leader(id,epoch,node_id,acquired_at) VALUES(1,2,'b',0)`))
	h.seasons.Store = h.s.AsLeader("a", 1)
	before := must(h.s.readSeason(t.Context(), seasonKey{core.ShowKey(1), 1}))
	if _, _, err := h.seasons.Next(t.Context()); !errors.Is(err, ErrNotLeader) {
		t.Errorf("%v", err)
	}
	if after := must(h.s.readSeason(t.Context(), seasonKey{core.ShowKey(1), 1})); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Errorf("%+v, was %+v", after, before)
	}
}

// Without a kept show the turn is one short question.
func TestSeasonsNothingKept(t *testing.T) {
	h := newHousehold(t)
	must(h.s.Add(t.Context(), Keep{TitleKey: core.MovieKey(1), Profile: "HD"}, owner))
	h.seasons.Known = func(context.Context) (bool, error) { t.Error("asked for the servers"); return true, nil }
	if did, wait, err := h.seasons.Next(t.Context()); did || wait != 0 || err != nil {
		t.Errorf("%t, %s, %v", did, wait, err)
	}
}
