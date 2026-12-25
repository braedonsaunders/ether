package newznab

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func keepCtx(ctx context.Context) context.Context {
	return core.WithIndexerPurpose(core.WithKeptBackground(ctx), core.IndexerPurposeKeep)
}

// A search with few requests asks a source by ID if it can and then by the main
// title, and nothing else: no second title, no categories. A full search after
// it still asks everything, and what that found answers both.
func TestKeepFewRequests(t *testing.T) {
	const caps = `<caps><limits max="100" default="100"/><searching><search available="yes" supportedParams="q"/><tv-search available="yes" supportedParams="%s"/></searching><categories><category id="5000" name="TV"><subcat id="5040" name="HD"/></category></categories></caps>`
	const item = `<item><title>Paper.Lanterns.S02.1080p.WEB-DL.H264-GRP</title><guid>g1</guid><link>https://index.invalid/1</link><enclosure url="https://index.invalid/1" length="1000000000" type="application/x-bittorrent"/><torznab:attr name="infohash" value="aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"/></item>`
	const all, title = "q,season,ep,tvdbid,tmdbid,imdbid", "Paper Lanterns S02"
	byID := func(q url.Values) bool { return q.Get("tvdbid") != "" }
	byName := func(q url.Values) bool { return q.Get("q") == title }
	for _, tc := range []struct {
		name, protocol, params string
		path                   string // the one that answers, other than /api
		finds                  func(url.Values) bool
		down                   bool
		asks                   []string // "id" or the text of each query
		full                   bool     // a full search asks more
		answer                 core.SourceAnswer
	}{
		{name: "by id", protocol: "torrent", params: all, finds: byID, asks: []string{"id"}},
		{name: "by name", protocol: "torrent", params: all, finds: byName, asks: []string{"id", title}},
		{name: "nothing", protocol: "torrent", params: all, asks: []string{"id", title}, full: true},
		{name: "nothing, no ids", protocol: "torrent", params: "q,season,ep", asks: []string{title}, full: true},
		{name: "nothing, usenet", params: all, asks: []string{"id", title}, full: true},
		{name: "another path", protocol: "torrent", params: all, path: "/api/newznab", asks: []string{"id", "id"}, full: true},
		{name: "down", protocol: "torrent", params: all, down: true, asks: []string{"id"}, answer: core.SourceFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var asked []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/xml")
				q := r.URL.Query()
				if q.Get("t") == "caps" {
					fmt.Fprintf(w, caps, tc.params)
					return
				}
				what := q.Get("q")
				if what == "" {
					what = "id"
				}
				asked = append(asked, what)
				if tc.down {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				if tc.path != "" && r.URL.Path != tc.path {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				rows := ""
				if tc.finds != nil && tc.finds(q) {
					rows = item
				}
				fmt.Fprint(w, `<rss xmlns:torznab="http://torznab.com/schemas/2015/feed"><channel>`+rows+`</channel></rss>`)
			}))
			defer srv.Close()
			cfg := testConfig(srv.URL)
			cfg.Protocol = tc.protocol
			c := New(cfg, nil, Options{HTTPClient: srv.Client()})
			season := core.SearchRequest{Type: core.TypeEpisode, IDs: core.IDs{TVDB: 7, TMDB: 8, IMDB: "tt0000009"}, Title: "Paper Lanterns", OriginalTitle: "Papierlaternen", Season: 2}
			few := core.WithFewRequests(keepCtx(t.Context()))
			for round, want := range [][]string{tc.asks, nil} {
				if tc.down && round > 0 {
					break
				}
				asked = nil
				ctx, answers := core.WithSourceAnswers(few)
				rows, err := c.Search(ctx, season)
				if (err != nil) != tc.down || (len(rows) > 0) != (tc.finds != nil) {
					t.Fatal(rows, err)
				}
				if !slices.Equal(asked, want) {
					t.Errorf("round %d asked %q, want %q", round, asked, want)
				}
				if unasked, _, _ := answers.Unasked(); unasked || answers.Answered() != (tc.answer == core.SourceAnswered) {
					t.Errorf("round %d: answered %v, unasked %v", round, answers.Answered(), unasked)
				}
			}
			if tc.down {
				return
			}
			asked = nil
			if _, err := c.Search(keepCtx(t.Context()), season); err != nil || tc.full && len(asked) < 4 {
				t.Errorf("a full search after it asked %q, %v", asked, err)
			}
			asked = nil
			if _, err := c.Search(few, season); err != nil || len(asked) != 0 {
				t.Errorf("after the full search it asked %q, %v", asked, err)
			}
		})
	}
}

// Of an indexer's day a search with few requests leaves all that Keep has not
// used beyond a quarter to the rest of Keep. Where a quarter is nothing, it never
// asks.
func TestKeepFewRequestsShare(t *testing.T) {
	for _, tc := range []struct{ daily, few, keep int }{{20, 5, 5}, {4, 1, 1}, {3, 0, 1}} {
		for _, mode := range []string{"memory", "database"} {
			t.Run(fmt.Sprint(tc.daily, mode), func(t *testing.T) {
				cfg := testConfig("https://index.invalid")
				cfg.DailyLimit = tc.daily
				clock := &fakeClock{t: time.Unix(1800000000, 0)}
				c := New(cfg, nil, Options{Now: clock.now})
				if mode == "database" {
					c = New(cfg, store.OpenTest(t), Options{Now: clock.now})
				}
				spend := func(ctx context.Context, want int) {
					t.Helper()
					n := 0
					var err error
					for ; n <= tc.daily; n++ {
						if err = c.reserve(ctx, "hit"); err != nil {
							break
						}
					}
					var share *core.KeepShareError
					var never *core.KeepPolicyError
					if tc.daily < 4 && core.FewRequests(ctx) {
						if n != 0 || !errors.As(err, &never) || never.Kind != core.KeepCoverageSourceLimit {
							t.Errorf("%d requests, %v", n, err)
						}
						return
					}
					if n != want || !errors.As(err, &share) || !share.Until.After(clock.now()) {
						t.Errorf("%d requests, want %d: %v", n, want, err)
					}
				}
				spend(core.WithFewRequests(keepCtx(t.Context())), tc.few)
				spend(keepCtx(t.Context()), tc.keep)
			})
		}
	}
}

// What a fleet says of a search: who answered, and why nobody could be asked.
func TestKeepSourceAnswers(t *testing.T) {
	began := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC) // of every synctest bubble
	until := began.Add(time.Hour)
	refused := func(ctx context.Context) error {
		core.NoteKeepPolicy(ctx, core.KeepCoverageSignedOut)
		return nil
	}
	for _, tc := range []struct {
		name     string
		search   func(context.Context) error
		charge   bool
		answered bool
		unasked  bool
		until    time.Duration // of a source held back
		held     bool
		again    time.Duration // when it can be asked, if it did not say so itself
		near     bool
		why      string
	}{
		{name: "nothing found", charge: true, answered: true},
		{name: "nothing it could be asked", unasked: true},
		{name: "signed out", search: refused, unasked: true, why: core.KeepCoverageSignedOut},
		{name: "signed out, found out by a request", search: refused, charge: true, why: core.KeepCoverageSignedOut},
		{name: "share spent", search: func(context.Context) error {
			return &core.KeepShareError{Kind: core.KeepCoverageIndexerShare, Until: until, Err: core.ErrBudgetExhausted}
		}, unasked: true, held: true, until: time.Hour, why: core.KeepCoverageIndexerShare},
		{name: "paused until a known time", search: func(context.Context) error {
			return &searchGapError{until: until, err: ErrIndexerPaused}
		}, unasked: true, held: true, until: time.Hour},
		{name: "paused", search: func(context.Context) error { return ErrIndexerPaused }, unasked: true, held: true},
		{name: "busy", search: func(context.Context) error { return core.ErrIndexerHostBusy }, unasked: true, held: true, again: turnSoon, near: true},
		{name: "its turn is near", search: func(context.Context) error { return &PacedBusyError{RetryAfter: 50 * time.Second} }, unasked: true, held: true, again: 50 * time.Second, near: true},
		{name: "its turn is far", search: func(context.Context) error { return &PacedBusyError{RetryAfter: 2 * time.Minute} }, unasked: true, held: true, again: 2 * time.Minute},
		{name: "busy after a request", search: func(context.Context) error { return core.ErrIndexerHostBusy }, charge: true, again: turnSoon, near: true},
		{name: "refused by the site", search: func(context.Context) error {
			return &core.SourceCooldownError{Until: until, Cause: core.ErrBudgetExhausted}
		}, charge: true, again: time.Hour},
		{name: "unreachable before it was asked", search: func(context.Context) error { return core.ErrSourceUnavailable }},
		{name: "failed", search: func(context.Context) error { return core.ErrSourceUnavailable }, charge: true},
		{name: "in part, with nothing", search: func(ctx context.Context) error { core.NoteSearchIncomplete(ctx); return nil }, charge: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := testConfig("https://site.invalid")
				cfg.Kind, cfg.Definition, cfg.Protocol = "cardigann", "x", "torrent"
				b := fewBackend(func(ctx context.Context, reserve func(context.Context, string) error) error {
					if tc.charge {
						if err := reserve(ctx, "hit"); err != nil {
							return err
						}
					}
					if tc.search != nil {
						return tc.search(ctx)
					}
					return nil
				})
				c := New(cfg, nil, Options{Backend: func(config.Indexer) (Backend, error) { return b, nil }})
				ctx, answers := core.WithSourceAnswers(keepCtx(t.Context()))
				_, _ = c.Search(ctx, core.SearchRequest{Type: core.TypeEpisode, Title: "Paper Lanterns", Season: 2})
				kinds := answers.Refusals()
				unasked, held, at := answers.Unasked()
				again, near := answers.Again()
				if held != tc.held || !at.Equal(again) || near != tc.near {
					t.Errorf("held %v until %s, again at %s, near %v", held, at, again, near)
				}
				if tc.until != 0 && !at.Equal(until) || tc.until == 0 && (at.IsZero() != (tc.again == 0) || !at.IsZero() && !at.Equal(began.Add(tc.again))) {
					t.Errorf("again at %s", at)
				}
				if answers.Answered() != tc.answered || unasked != tc.unasked || strings.Join(kinds, ",") != tc.why {
					t.Errorf("answered %v, unasked %v %q", answers.Answered(), unasked, kinds)
				}
			})
		})
	}
}

// Searches that share one request share its answer: each knows that the source
// answered.
func TestKeepSourceAnswersShared(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := testConfig("https://site.invalid")
		cfg.Kind, cfg.Definition, cfg.Protocol = "cardigann", "x", "torrent"
		gate, asked := make(chan struct{}), 0
		b := fewBackend(func(ctx context.Context, reserve func(context.Context, string) error) error {
			asked++
			<-gate
			return reserve(ctx, "hit")
		})
		m := NewManager(nil, []config.Indexer{cfg}, Options{Backend: func(config.Indexer) (Backend, error) { return b, nil }})
		defer m.Close()
		var answers [2]*core.SourceAnswers
		var wg sync.WaitGroup
		for i := range answers {
			var ctx context.Context
			ctx, answers[i] = core.WithSourceAnswers(keepCtx(t.Context()))
			wg.Go(func() {
				if _, err := m.Search(ctx, core.SearchRequest{Type: core.TypeEpisode, Title: "Paper Lanterns", Season: 2}); err != nil {
					t.Error(err)
				}
			})
			synctest.Wait()
		}
		close(gate)
		wg.Wait()
		if asked != 1 || !answers[0].Answered() || !answers[1].Answered() {
			t.Errorf("asked %d times, answered %v and %v", asked, answers[0].Answered(), answers[1].Answered())
		}
	})
}

// A source whose turn did not come in the search's time did not answer; it is
// not one that could not be asked.
func TestKeepSourceAnswersOutOfTime(t *testing.T) {
	ctx, answers := core.WithSourceAnswers(keepCtx(t.Context()))
	_, done := withSourcePart(ctx, core.IndexerSource{})
	done(context.DeadlineExceeded)
	if unasked, _, _ := answers.Unasked(); unasked || answers.Answered() {
		t.Errorf("unasked %v, answered %v", unasked, answers.Answered())
	}
}

// Another Keep search waits for the request of one with few requests at the
// same indexer, holding nothing meanwhile. One with few requests does not wait.
func TestKeepWaitsForFewRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := testConfig("https://index.invalid")
		c := New(cfg, nil, Options{})
		keep := keepCtx(t.Context())
		few := core.WithFewRequests(keep)
		release, err := c.hosts.Acquire(few, cfg.URL, c.indexerID())
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := c.keepAdmission(few, cfg.URL, "hit"); !errors.Is(err, core.ErrIndexerHostBusy) {
			t.Errorf("another with few requests: %v", err)
		}
		var got error
		done := false
		go func() {
			_, free, err := c.keepAdmission(keep, cfg.URL, "hit")
			if err == nil {
				free()
			}
			got, done = err, true
		}()
		synctest.Wait()
		if done || c.mem.pendingHits != 0 {
			t.Errorf("it did not wait: %v, %d requests held", got, c.mem.pendingHits)
		}
		release()
		synctest.Wait()
		if !done || got != nil {
			t.Errorf("then %v, %v", done, got)
		}
		gone, cancel := context.WithCancel(keep)
		cancel()
		release, err = c.hosts.Acquire(few, cfg.URL, c.indexerID())
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		if waited, err := c.hosts.AfterFew(gone, cfg.URL, c.indexerID()); !waited || !errors.Is(err, context.Canceled) {
			t.Errorf("out of time: %v, %v", waited, err)
		}
	})
}

// Whenever a search with few requests takes the indexer while another Keep
// search is on its way in, and once more after that, the other one waits and
// comes through.
func TestKeepAdmissionBesideFewRequests(t *testing.T) {
	reached := 0
	for n := 1; n <= 12; n++ {
		synctest.Test(t, func(t *testing.T) {
			cfg := testConfig("https://index.invalid")
			keep := keepCtx(t.Context())
			few := core.WithFewRequests(keep)
			var c *Client
			var calls int
			var armed bool
			c = New(cfg, nil, Options{Now: func() time.Time {
				if armed {
					if calls++; calls == n {
						armed = false
						reached++
						release, err := c.hosts.Acquire(few, cfg.URL, c.indexerID())
						if err != nil {
							return time.Now() // the other one is in
						}
						go func() {
							time.Sleep(time.Second)
							release()
							if release, err := c.hosts.Acquire(few, cfg.URL, c.indexerID()); err == nil {
								time.Sleep(time.Second)
								release()
							}
						}()
					}
				}
				return time.Now()
			}})
			armed = true
			_, free, err := c.keepAdmission(keep, cfg.URL, "hit")
			armed = false
			if err != nil {
				t.Errorf("taken at reading %d of the clock: %v", n, err)
				return
			}
			free()
			if c.mem.pendingHits != 0 || c.mem.hits != 0 {
				t.Errorf("%d: %+v is still charged", n, c.mem)
			}
		})
	}
	if reached == 0 {
		t.Error("the indexer was never taken")
	}
}

// A query that a search with few requests has under way, and may be refused by
// its smaller share, is not another's: that one asks for itself.
func TestKeepFewRequestsAreNotShared(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var asked atomic.Int32
		gate := make(chan struct{})
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Query().Get("t") != "caps" {
				asked.Add(1)
				<-gate
			}
			return &http.Response{Request: r, Header: http.Header{}, StatusCode: 200, Body: io.NopCloser(strings.NewReader("<rss><channel/></rss>"))}, nil
		})
		cfg := testConfig("https://index.invalid")
		cfg.UnlimitedDailyLimit = true
		c := New(cfg, nil, Options{UnguardedTransportForTests: rt, MaxPerHost: -1})
		query := url.Values{"t": {"search"}, "q": {"Paper Lanterns S02"}}
		id := c.identityFor(config.RequestSearch, cfg.URL, config.IdentityMediaTypeForSearch(core.SearchRequest{Type: core.TypeEpisode}))
		var wg sync.WaitGroup
		for _, ctx := range []context.Context{core.WithFewRequests(keepCtx(t.Context())), keepCtx(t.Context())} {
			wg.Go(func() {
				if _, err := c.doSearch(ctx, query, id, config.IdentityMediaTypeForSearch(core.SearchRequest{Type: core.TypeEpisode})); err != nil {
					t.Error(err)
				}
			})
			synctest.Wait()
		}
		if n := asked.Load(); n != 2 {
			t.Errorf("%d requests, want one each", n)
		}
		close(gate)
		wg.Wait()
	})
}

type fewBackend func(context.Context, func(context.Context, string) error) error

func (b fewBackend) Search(ctx context.Context, _ core.SearchRequest, reserve func(context.Context, string) error) ([]core.Release, error) {
	return nil, b(ctx, reserve)
}

func (b fewBackend) ResolveTorrent(_ context.Context, r core.Release, _ func(context.Context, string) error) (core.Release, error) {
	return r, nil
}

func (b fewBackend) FetchNZB(context.Context, core.Release, func(context.Context, string) error) ([]byte, error) {
	return nil, errors.New("not here")
}

// A source that hangs until the time of a Keep search is over has failed, whatever kind it
// is, and is left out after some of those. When the caller has left that says nothing.
func TestKeepSourceThatHangs(t *testing.T) {
	for _, kind := range []string{"cardigann", "stremio"} {
		for _, cause := range []error{core.ErrSearchCeiling, nil} {
			t.Run(fmt.Sprint(kind, ", ", cause), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					cfg := testConfig("https://site.invalid")
					cfg.Kind, cfg.Definition, cfg.Protocol = kind, "x", "torrent"
					asked := 0
					b := fewBackend(func(ctx context.Context, reserve func(context.Context, string) error) error {
						if err := reserve(ctx, "hit"); err != nil {
							return err
						}
						asked++
						<-ctx.Done()
						return ctx.Err()
					})
					c := New(cfg, nil, Options{Backend: func(config.Indexer) (Backend, error) { return b, nil }})
					for range backgroundBreakerThreshold + 3 {
						ctx, stop := context.WithTimeoutCause(keepCtx(t.Context()), 30*time.Second, cause)
						_, _ = c.Search(ctx, core.SearchRequest{Type: core.TypeEpisode, Title: "Paper Lanterns", Season: 2})
						stop()
					}
					want := backgroundBreakerThreshold + 3
					if cause != nil {
						want = backgroundBreakerThreshold
					}
					if asked != want {
						t.Errorf("asked %d times, want %d", asked, want)
					}
				})
			})
		}
	}
}
