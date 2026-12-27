package resolver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"weak"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/newznab"
)

// kindsHouse is a household with a source of each kind, that counts the requests at each.
// The profile "all" may ask all of them but "more", which "wide" may ask too.
type kindsHouse struct {
	*Service
	cfg  config.Config
	mu   sync.Mutex
	sent map[string]int
	does string // what each source does: rows, empty, fails or later
}

var kindsOfSource = []string{"usenet", "tracker", "site", "addon", "hosted", "more"}

func (h *kindsHouse) note(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sent[id]++
}

// asks has a version search, and says how often each source was asked.
func (h *kindsHouse) asks(t *testing.T, q core.KeepRound) (core.KeepReview, []string, string) {
	t.Helper()
	clear(h.sent)
	q.Now = time.Now()
	r, asked, err := h.ReviewVersionForKeep(t.Context(), matrixTitle(), q)
	if err != nil && !errors.Is(err, core.ErrSourceUnavailable) {
		t.Fatal(err)
	}
	return r, asked, h.requests()
}

func (h *kindsHouse) requests() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for _, id := range kindsOfSource {
		out = append(out, fmt.Sprint(h.sent[id]))
	}
	return strings.Join(out, " ")
}

type kindsSite struct {
	h  *kindsHouse
	id string
}

func (s kindsSite) SearchDependsOnPurpose(context.Context) bool { return s.id == "hosted" }

func (s kindsSite) Search(ctx context.Context, _ core.SearchRequest, reserve func(context.Context, string) error) ([]core.Release, error) {
	if err := reserve(ctx, "hit"); err != nil {
		return nil, err
	}
	s.h.note(s.id)
	switch s.h.does {
	case "fails":
		return nil, core.ErrSourceUnavailable
	case "rows":
		return []core.Release{{ID: s.id, GUID: s.id, Name: "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-GRP", InfoHash: fmt.Sprintf("%040x", len(s.id)), Protocol: core.ProtocolTorrent, Size: 8e9}}, nil
	}
	return nil, nil
}

func (kindsSite) FetchNZB(context.Context, core.Release, func(context.Context, string) error) ([]byte, error) {
	return nil, core.ErrNotFound
}

func (kindsSite) ResolveTorrent(_ context.Context, r core.Release, _ func(context.Context, string) error) (core.Release, error) {
	return r, nil
}

func newKindsHouse(t *testing.T, does string) *kindsHouse {
	t.Helper()
	h := &kindsHouse{sent: map[string]int{}, does: does, cfg: testCfg()}
	h.cfg.Quality.Rules, h.cfg.Keep.Enabled = nil, true
	h.cfg.Indexers = []config.Indexer{
		{ID: "usenet", Name: "News", URL: "https://usenet.invalid", APIKey: "k", Enabled: true},
		{ID: "tracker", Name: "Tracker", URL: "https://tracker.invalid", APIKey: "k", Enabled: true, Protocol: "torrent"},
		{ID: "more", Name: "More", URL: "https://more.invalid", APIKey: "k", Enabled: true, Protocol: "torrent"},
		{ID: "site", Name: "Site", URL: "https://site.invalid", Kind: config.IndexerKindCardigann, Definition: "x", Protocol: "torrent", Enabled: true},
		{ID: "addon", Name: "Links", Kind: config.IndexerKindAddon, Plugin: "a", Protocol: "torrent", Enabled: true},
		{ID: "hosted", Name: "Hosted", Kind: config.IndexerKindAddon, Plugin: "b", Protocol: "torrent", Enabled: true},
	}
	first := h.cfg.Quality.Profiles[0]
	for name, of := range map[string][]string{"all": kindsOfSource[:5], "small": kindsOfSource[:5], "wide": kindsOfSource} {
		p := first
		p.Name, p.Sources = name, sources("", of...)
		switch name { // nothing else that they want is a question to the sources
		case "small":
			p.MaxHeight, p.AllowHDR, p.QualityOrder, p.ReleaseRules = 1080, false, nil, plainRule("prefer", "source", "webdl")
		case "wide":
			p.MaxHeight, p.AllowHDR, p.Upgrade = 2160, true, upgradeSettings()
		}
		h.cfg.Quality.Profiles = append(slices.Clone(h.cfg.Quality.Profiles), p)
	}
	m := newznab.NewManager(nil, h.cfg.Indexers, newznab.Options{
		Backend: func(c config.Indexer) (newznab.Backend, error) { return kindsSite{h, c.ID}, nil },
		UnguardedTransportForTests: houseTransport(func(r *http.Request) (*http.Response, error) {
			id, _, _ := strings.Cut(r.URL.Host, ".")
			answer := func(status int, body string, header http.Header) (*http.Response, error) {
				return &http.Response{StatusCode: status, Header: header, Request: r, Body: io.NopCloser(strings.NewReader(body))}, nil
			}
			if r.URL.Query().Get("t") == "caps" {
				return answer(200, houseCaps, http.Header{})
			}
			h.note(id)
			switch h.does {
			case "fails":
				return answer(500, "", http.Header{})
			case "later":
				return answer(429, "", http.Header{"Retry-After": {"7200"}})
			case "rows":
				hash := ""
				if id != "usenet" {
					hash = `<torznab:attr xmlns:torznab="t" name="infohash" value="` + fmt.Sprintf("%040x", len(id)*100) + `"/>`
				}
				return answer(200, `<rss><channel><item><title>The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-GRP</title><guid>https://`+r.URL.Host+`/1</guid><size>8000000000</size><link>https://`+r.URL.Host+`/get/1</link><category>2000</category>`+hash+`</item></channel></rss>`, http.Header{})
			}
			return answer(200, `<rss><channel></channel></rss>`, http.Header{})
		})})
	t.Cleanup(m.Close)
	accounts := debrid.NewService(config.Debrid{Providers: []config.DebridProvider{{ID: "rd", Kind: config.DebridRealDebrid, APIKey: "k", Enabled: true}}}, debrid.Options{
		Logger: slog.New(slog.DiscardHandler),
		NewProvider: func(config.DebridProvider, debrid.ProviderOptions) (debrid.Provider, error) {
			return &realDebridLike{inAcct: map[string]string{}}, nil
		}})
	t.Cleanup(accounts.Close)
	h.Service = New(debrid.NewIndexer(m, accounts), nil, nil, h.cfg, Options{KeepUsenet: func() bool { return true }, KeepMayFetch: func(core.Release) bool { return true }})
	t.Cleanup(func() { _ = h.Service.Close() })
	return h
}

// The versions of a title cost each source one request in a round, whatever it answers.
func TestVersionsCostOneSearch(t *testing.T) {
	for _, does := range []string{"rows", "empty", "fails", "later"} {
		t.Run(does, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, began := newKindsHouse(t, does), time.Now()
				small, wide, all := core.KeepRound{Profile: "small", Since: began}, core.KeepRound{Profile: "wide", Since: began}, core.KeepRound{Profile: "all", Since: began}
				all.Due = []string{"small"}
				r, asked, sent := h.asks(t, all)
				if sent != "1 1 1 1 1 0" || !slices.Equal(asked, []string{"small"}) {
					t.Fatalf("the first: %s for %v", sent, asked)
				}
				time.Sleep(time.Minute)
				if again, asked, sent := h.asks(t, small); sent != "0 0 0 0 0 0" || asked != nil || len(again.Eligible) != len(r.Eligible) {
					t.Errorf("the second: %s for %v, %d of %d releases", sent, asked, len(again.Eligible), len(r.Eligible))
				}
				if one := newKindsHouse(t, does); true {
					_, _ = one.ReviewForKeep(t.Context(), matrixTitle(), "all")
					if got := one.requests(); got != "1 1 1 1 1 0" {
						t.Errorf("one version: %s", got)
					}
				}
				// All of them at once is one search too.
				h = newKindsHouse(t, does)
				all.Due = []string{"small", "wide"}
				_, _, sent = h.asks(t, all)
				_, _, two := h.asks(t, small)
				if _, _, three := h.asks(t, wide); sent != "1 1 1 1 1 1" || two+three != strings.Repeat("0 0 0 0 0 0", 2) {
					t.Errorf("three versions: %s, then %s, then %s", sent, two, three)
				}
			})
		})
	}
}

// Who has an answer, and who asks: one that may ask more than was asked, or for whom the
// round is too old, or whose settings changed.
func TestWhoARoundServes(t *testing.T) {
	for _, tc := range []struct {
		name string
		wait time.Duration
		do   func(h *kindsHouse, q *core.KeepRound)
		asks bool
	}{
		{"at once", 0, nil, false},
		{"within the hour", 59 * time.Minute, nil, false},
		{"an hour later", time.Hour, nil, true},
		{"it began after that search", time.Minute, func(_ *kindsHouse, q *core.KeepRound) { q.Since = time.Now() }, true},
		{"one source more", 0, func(_ *kindsHouse, q *core.KeepRound) { q.Profile = "wide" }, true},
		{"other settings", 0, func(h *kindsHouse, _ *core.KeepRound) { h.UpdateConfig(h.cfg) }, true},
		{"after a restart", 0, func(h *kindsHouse, _ *core.KeepRound) { h.keepRounds.last = nil }, true},
		{"the title made room", 0, func(h *kindsHouse, _ *core.KeepRound) {
			for n := range keepRoundsMost {
				h.keepRounds.put(&keepRound{title: core.MovieKey(int64(900 + n)), at: time.Now()}, h.keepRounds.gen)
			}
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newKindsHouse(t, "empty")
				began := time.Now()
				h.asks(t, core.KeepRound{Profile: "all", Since: began})
				time.Sleep(tc.wait)
				q := core.KeepRound{Profile: "small", Since: began}
				if tc.do != nil {
					tc.do(h, &q)
				}
				if _, _, sent := h.asks(t, q); (sent != "0 0 0 0 0 0") != tc.asks {
					t.Errorf("sent %s", sent)
				}
			})
		})
	}
}

// What a round found leaves the memory after an hour, also if nobody asks again.
func TestRoundsLeaveTheMemory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newKindsHouse(t, "rows")
		h.asks(t, core.KeepRound{Profile: "all", Since: time.Now()})
		h.keepRounds.mu.Lock()
		had := len(h.keepRounds.last)
		h.keepRounds.mu.Unlock()
		time.Sleep(keepRoundTime + time.Second)
		h.keepRounds.mu.Lock()
		defer h.keepRounds.mu.Unlock()
		if had != 1 || len(h.keepRounds.last) != 0 {
			t.Errorf("%d, then %d", had, len(h.keepRounds.last))
		}
	})
}

// One that another took the place of leaves it at once, and does not wait for its hour.
func TestReplacedRoundsLeaveTheMemory(t *testing.T) {
	var k keepRounds
	add := func(n int) weak.Pointer[keepRound] {
		r := &keepRound{title: core.MovieKey(int64(n)), at: time.Now()}
		k.put(r, k.gen)
		return weak.Make(r)
	}
	first := add(1)
	for n := range keepRoundsMost {
		add(n + 2)
	}
	last := add(20)
	if runtime.GC(); first.Value() != nil || last.Value() == nil {
		t.Error("the ninth title did not take the place of the first")
	}
	k.drop()
	if runtime.GC(); last.Value() != nil {
		t.Error("it is there after a change of the settings")
	}
}

// All rounds together have so many rows at most, the last one whatever it has; there is one
// timer while there is a round, and none after the last, nor after the end.
func TestRoundsAreLimited(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var k keepRounds
		put := func(title, rows int) {
			k.put(&keepRound{title: core.MovieKey(int64(title)), at: time.Now(), rows: make([]core.Release, rows)}, k.gen)
		}
		has := func(want ...int64) {
			t.Helper()
			var got []int64
			for _, r := range k.last {
				got = append(got, r.title.TMDB())
			}
			if !slices.Equal(got, want) || (k.sweep != nil) != (len(want) > 0) {
				t.Errorf("%v, a timer %v; want %v", got, k.sweep != nil, want)
			}
		}
		put(1, 4000)
		put(2, 4000)
		put(3, 2000)
		has(1, 2, 3)
		put(4, 5000)
		has(3, 4)
		put(5, keepRoundsRows+1)
		has(5)
		time.Sleep(keepRoundTime / 2)
		put(6, 0)
		has(6)
		time.Sleep(keepRoundTime/2 + time.Second)
		has(6) // the timer of the one before it is over
		k.drop()
		has()
		put(7, 1)
		k.close()
		has()
		put(8, 1)
		has()
	})
}

// A round is no answer for NZBs if none were kept when it was asked, and one with nobody to
// ask is none that anything is read of.
func TestRoundsAndWhoWasAsked(t *testing.T) {
	h := newKindsHouse(t, "rows")
	q := core.KeepRound{Profile: "all", Now: time.Now()}
	r := &keepRound{at: q.Now, usenet: false}
	if h.keepsNZBs() == h.roundServes(r, q, core.SearchRequest{}) {
		t.Errorf("Usenet is on %v, and it serves %v", h.keepsNZBs(), !h.keepsNZBs())
	}
	r.usenet = true
	if !h.roundServes(r, q, core.SearchRequest{}) {
		t.Error("one that nobody could be asked for is asked for again at once")
	}
	if q.Now = q.Now.Add(nobodyFor); h.roundServes(r, q, core.SearchRequest{}) {
		t.Error("and never again")
	}
}

// The versions of the tests, by the indexers that their profiles may use.
var versionProfiles = map[string][]string{"tracker": {"tor"}, "special": {"vip"}, "both": {"tor", "vip"}, "nobody": {"gone"}}

func newVersionHouse(t *testing.T) *sourceHouse {
	h := newSourceHouse(t, func(c *config.Config) {
		c.Keep.Enabled = true
		first := c.Quality.Profiles[0]
		for name, of := range versionProfiles {
			p := first
			p.Name, p.Sources = name, sources("", of...)
			c.Quality.Profiles = append(slices.Clone(c.Quality.Profiles), p)
		}
	})
	h.titles["tor"], h.titles["vip"] = "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-GRP", "The.Signal.1999.1080p.BluRay.x264-GRP"
	return h
}

// says is a review in words: what it has, and what it went without, from now.
func says(r core.KeepReview, err error) string {
	var out []string
	for _, rel := range r.Eligible {
		out = append(out, rel.IndexerID)
	}
	var gap *core.KeepGapError
	switch {
	case errors.As(err, &gap):
		out = append(out, fmt.Sprintf("missing for %s, nobody %v", time.Until(gap.Until).Round(time.Minute), gap.Nobody))
	case errors.Is(err, core.ErrSourceUnavailable):
		out = append(out, "missing")
	case err != nil:
		out = append(out, err.Error())
	}
	return strings.Join(append(out, fmt.Sprint("rows ", r.IndexerRows)), ", ")
}

// What a version has of a search for several is what it would have had of its own: what its
// sources list, which of them are missing, when to ask again and whether anybody answered.
func TestVersionAnswersAsAlone(t *testing.T) {
	profiles := []string{"both", "tracker", "special", "nobody"}
	for _, tc := range []struct {
		name string
		set  func(*sourceHouse)
		want [4]string
	}{
		{"all answer", func(*sourceHouse) {}, [4]string{"vip, tor, rows 2", "tor, rows 1", "vip, rows 1", "rows 0"}},
		{"one fails", func(h *sourceHouse) { h.down = "tor" }, [4]string{"vip, missing, rows 1", "missing for 30m0s, nobody true, rows 0", "vip, rows 1", "rows 0"}},
		{"one never answers", func(h *sourceHouse) { h.slow = "tor" }, [4]string{"vip, missing, rows 1", "missing for 30m0s, nobody true, rows 0", "vip, rows 1", "rows 0"}},
		{"one says when", func(h *sourceHouse) { h.later = "vip" }, [4]string{"tor, missing for 1h0m0s, nobody false, rows 1", "tor, rows 1", "missing for 1h0m0s, nobody true, rows 0", "rows 0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newVersionHouse(t)
				tc.set(h)
				ask := func(h *sourceHouse, profile string, due ...string) string {
					ctx, coverage := core.WithSearchCoverage(t.Context())
					r, _, err := h.ReviewVersionForKeep(ctx, matrixTitle(), core.KeepRound{Profile: profile, Now: time.Now(), Due: due})
					if kinds := coverage.KeepCoverage(); len(kinds) > 0 {
						t.Errorf("%s: refused as %v", profile, kinds)
					}
					return says(r, err)
				}
				for i, profile := range profiles {
					if got := ask(h, profile, profiles[1:]...); got != tc.want[i] {
						t.Errorf("%s: %q, want %q", profile, got, tc.want[i])
					}
					alone := newVersionHouse(t)
					tc.set(alone)
					if got := says(alone.ReviewForKeep(t.Context(), matrixTitle(), profile)); got != tc.want[i] {
						t.Errorf("%s by itself: %q, want %q", profile, got, tc.want[i])
					}
				}
				if h.requests != 2 {
					t.Errorf("%d requests", h.requests)
				}
			})
		})
	}
}

// Whoever has a title searched for hears what became of the sources, for a title in one
// version and in several: a list of titles goes by it.
func TestAnswersReachWhoAsks(t *testing.T) {
	for _, tc := range []struct {
		name     string
		set      func(*sourceHouse)
		answered bool
		again    time.Duration
	}{
		{"it answers", func(*sourceHouse) {}, true, 0},
		{"it fails", func(h *sourceHouse) { h.down = "tor" }, false, 0},
		{"it says when", func(h *sourceHouse) { h.later = "tor" }, false, time.Hour},
	} {
		synctest.Test(t, func(t *testing.T) {
			for _, several := range []bool{false, true} {
				h := newVersionHouse(t)
				tc.set(h)
				ctx, a := core.WithSourceAnswers(core.WithListSearch(t.Context()))
				if several {
					_, _, _ = h.ReviewVersionForKeep(ctx, matrixTitle(), core.KeepRound{Profile: "tracker", Now: time.Now()})
				} else {
					_, _ = h.ReviewForKeep(ctx, matrixTitle(), "tracker")
				}
				if at, _ := a.Again(); !a.Noted() || a.Answered() != tc.answered || at.IsZero() != (tc.again == 0) || tc.again != 0 && time.Until(at) != tc.again {
					t.Errorf("%s, several %v: noted %v, answered %v, again at %v", tc.name, several, a.Noted(), a.Answered(), at)
				}
			}
		})
	}
}

// Each version hears of its own sources, whether it is the one that asked or takes what was
// asked for all of them. So one whose source is away does not hear that the other's answered.
func TestAnswersReachEachVersion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, away := range []string{"tor", "vip"} {
			for _, order := range [][]string{{"tracker", "special"}, {"special", "tracker"}} {
				h := newVersionHouse(t)
				h.later = away
				for n, profile := range order {
					ctx, a := core.WithSourceAnswers(core.WithListSearch(t.Context()))
					_, _, _ = h.ReviewVersionForKeep(ctx, matrixTitle(), core.KeepRound{Profile: profile, Now: time.Now(), Due: order[1:]})
					answers := (away == "tor") == (profile == "special")
					if at, _ := a.Again(); !a.Noted() || a.Answered() != answers || at.IsZero() != answers {
						t.Errorf("%s is away, turn %d of %s: noted %v, answered %v, again at %v", away, n+1, profile, a.Noted(), a.Answered(), at)
					}
				}
				if h.requests != 2 {
					t.Errorf("%s is away: %d requests", away, h.requests)
				}
			}
		}
	})
}

// Who is asked for is who is to be searched for. One that only waits beside them costs
// nobody a request, and is served if all that it may ask was asked.
func TestWhoIsAskedForVersions(t *testing.T) {
	for _, tc := range []struct{ first, due, beside, asked, serves string }{
		{"both", "", "tracker", "tor vip", "tracker"},
		{"tracker", "", "both", "tor", ""},
		{"tracker", "", "special", "tor", ""},
		{"tracker", "special", "both", "tor vip", "special both"},
	} {
		h := newVersionHouse(t)
		q := core.KeepRound{Profile: tc.first, Now: time.Now(), Beside: []string{tc.beside}}
		if tc.due != "" {
			q.Due = []string{tc.due}
		}
		_, serves, err := h.ReviewVersionForKeep(t.Context(), matrixTitle(), q)
		if who := h.whom(); err != nil || who != tc.asked || strings.Join(serves, " ") != tc.serves {
			t.Errorf("%+v: asked %s for %v, %v", tc, who, serves, err)
		}
	}
}

// A version is ranked by what holds at its own turn: what somebody blocked or pinned since
// the sources were asked counts, and nobody is asked for that.
func TestVersionRanksByItsOwnTurn(t *testing.T) {
	h := newVersionHouse(t)
	ask := func() (string, bool) {
		r, _, err := h.ReviewVersionForKeep(t.Context(), matrixTitle(), core.KeepRound{Profile: "both", Now: time.Now()})
		if err != nil {
			t.Fatal(err)
		}
		return says(r, nil), r.Strict
	}
	if got, _ := ask(); got != "vip, tor, rows 2" || h.whom() != "tor vip" {
		t.Fatal(got)
	}
	r, _, _ := h.ReviewVersionForKeep(t.Context(), matrixTitle(), core.KeepRound{Profile: "both", Now: time.Now()})
	best := r.Eligible[0]
	if n := len(h.keepRounds.last); n != 1 {
		t.Fatalf("%d rounds", n) // it is by this that nobody is asked below
	}
	if err := h.MarkBad(t.Context(), best.ID, "blocked"); err != nil {
		t.Fatal(err)
	}
	if got, _ := ask(); got != "tor, rows 2" || h.whom() != "" {
		t.Errorf("after a block: %s", got)
	}
	if _, err := h.PinWithFallback(t.Context(), matrixTitle().Key, "", best, "", false); err != nil {
		t.Fatal(err)
	}
	if got, strict := ask(); !strict || h.whom() != "" {
		t.Errorf("after a pin: %s, strict %v", got, strict)
	}
}
