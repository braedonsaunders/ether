package livetv

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// stepClock is a clock that a test moves. Its timers fire when it passes them.
type stepClock struct {
	mu     sync.Mutex
	now    time.Time
	timers map[*time.Timer]time.Time
}

func newStepClock(now time.Time) *stepClock {
	return &stepClock{now: now, timers: map[*time.Timer]time.Time{}}
}

func (c *stepClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *stepClock) NewTimer(d time.Duration) *time.Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	timer := time.NewTimer(time.Hour)
	c.timers[timer] = c.now.Add(d)
	return timer
}

func (c *stepClock) Set(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = now
	for timer, at := range c.timers {
		if !at.After(now) {
			timer.Reset(0)
			delete(c.timers, timer)
		}
	}
}

// slowCatalog has one film, and at times it takes too long to say so.
type slowCatalog struct {
	core.Catalog
	slow func() bool
}

func (c slowCatalog) Get(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	if c.slow() {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return &core.Title{Key: key, Type: core.TypeMovie, ContentRating: "G", EnforcementRating: "G"}, nil
}

type runningShow struct {
	from, to time.Duration // from the start
	rating   string
}

func runningGuide(start time.Time, shows ...runningShow) string {
	at := func(d time.Duration) string { return start.Add(d).UTC().Format("20060102150405") + " +0000" }
	var b strings.Builder
	b.WriteString(`<?xml version="1.0"?><tv><channel id="one"><display-name>One</display-name></channel>`)
	for i, p := range shows {
		fmt.Fprintf(&b, `<programme channel="one" start="%s" stop="%s"><title>Show %d</title>`, at(p.from), at(p.to), i)
		if p.rating != "" {
			fmt.Fprintf(&b, `<rating system="MPAA"><value>%s</value></rating>`, p.rating)
		}
		b.WriteString(`</programme>`)
	}
	b.WriteString(`</tv>`)
	return b.String()
}

func runningChannel(t *testing.T, s *Service, url, unrated string, start time.Time, shows ...runningShow) Channel {
	t.Helper()
	src := Source{ID: "provider", Name: "Provider", UnratedRating: unrated, Playlist: "#EXTM3U\n#EXTINF:-1 tvg-id=\"one\",One\n" + url + "/live/1.ts\n"}
	if len(shows) > 0 {
		src.Guide = runningGuide(start, shows...)
	}
	if _, err := s.ImportSource(t.Context(), src); err != nil {
		t.Fatal(err)
	}
	channels, err := s.Channels(t.Context())
	if err != nil || len(channels) != 1 {
		t.Fatalf("%d channels: %v", len(channels), err)
	}
	return channels[0]
}

// A running channel follows the guide and the viewer's rules. The rows go
// through the times at which it is looked at, one after the other.
func TestWhenARunningChannelEnds(t *testing.T) {
	const minute, hour = time.Minute, time.Hour
	never := 100 * hour
	refused := fmt.Errorf("dial: %w", syscall.ECONNREFUSED)
	cartoon := runningShow{-hour, 10 * minute, "G"}
	for _, tc := range []struct {
		name    string
		limit   string // the viewer's, "" for none
		own     bool   // it stands in the account, and nothing in Live TV
		shows   []runningShow
		rating  string        // the channel's own
		away    time.Duration // the database is away from then on
		slow    time.Duration // no read is done in time from then on
		title   bool          // the channel shows a title of the library
		unrated string        // the source's rating for what has none
		lost    bool          // it isn't in memory
		silent  bool          // and it doesn't even refuse
		noise   bool          // a read that failed looks like a no
		account time.Duration // the account's own limit is set then
		ends    time.Duration // from the start, 0: it goes on for two hours
		within  time.Duration // or that much later
	}{
		{name: "a programme above the limit", limit: "PG", shows: []runningShow{cartoon, {10 * minute, hour, "R"}}, ends: 10 * minute},
		{name: "a programme within the limit", limit: "PG", shows: []runningShow{cartoon, {10 * minute, 3 * hour, "PG"}}},
		{name: "without a limit", shows: []runningShow{cartoon, {10 * minute, 3 * hour, "R"}}},
		{name: "no guide, the channel's own rating", limit: "PG", rating: "G"},
		{name: "a gap of a second", limit: "PG", shows: []runningShow{cartoon, {10*minute + time.Second, 3 * hour, "G"}}},
		{name: "a gap of a minute", limit: "PG", shows: []runningShow{cartoon, {11 * minute, 3 * hour, "G"}}},
		{name: "a gap of a minute, then above the limit", limit: "PG", shows: []runningShow{cartoon, {11 * minute, 3 * hour, "R"}}, ends: 11 * minute},
		{name: "a gap of an hour", limit: "PG", shows: []runningShow{cartoon, {70 * minute, 3 * hour, "G"}}, ends: 15 * minute},
		{name: "a gap of an hour on a rated channel", limit: "PG", rating: "G", shows: []runningShow{cartoon, {70 * minute, 3 * hour, "G"}}},
		{name: "they overlap", limit: "PG", shows: []runningShow{{-hour, 10*minute + 30*time.Second, "G"}, {10 * minute, 3 * hour, "PG"}}},
		{name: "they overlap, the new one above the limit", limit: "PG", shows: []runningShow{{-hour, 10*minute + 30*time.Second, "G"}, {10 * minute, 3 * hour, "R"}}, ends: 10 * minute},
		{name: "an outage, above the limit", limit: "PG", away: 5 * minute, shows: []runningShow{cartoon, {10 * minute, hour, "R"}}, ends: 10 * minute},
		{name: "an outage, within the limit", limit: "PG", away: 5 * minute, shows: []runningShow{cartoon, {10 * minute, 4 * hour, "PG"}}},
		{name: "an outage, without a limit", away: 5 * minute, shows: []runningShow{cartoon, {10 * minute, hour, "R"}}},
		{name: "an outage without an answer, two changes", limit: "PG", away: 5 * minute, silent: true,
			shows: []runningShow{cartoon, {10 * minute, 20 * minute, "PG"}, {20 * minute, hour, "R"}}, ends: 20 * minute},
		{name: "an outage, no rating on what is next", limit: "PG", own: true, away: 5 * minute, shows: []runningShow{cartoon, {10 * minute, 3 * hour, ""}}, ends: 10 * minute},
		{name: "an outage, the provider's rating for what is next", limit: "PG", own: true, unrated: "G", away: 5 * minute, shows: []runningShow{cartoon, {10 * minute, 4 * hour, ""}}},
		{name: "an outage, a rating nobody can look up", limit: "PG", unrated: "G", lost: true, away: 5 * minute, shows: []runningShow{cartoon, {10 * minute, 3 * hour, ""}}, ends: 10 * minute},
		{name: "a slow database, with a limit", limit: "PG", slow: 5 * minute, shows: []runningShow{cartoon, {10 * minute, 3 * hour, "PG"}}},
		{name: "a slow database, a title", limit: "PG", title: true, slow: 5 * minute},
		{name: "a slow database, without a limit", slow: 5 * minute, shows: []runningShow{cartoon, {10 * minute, 3 * hour, "R"}}},
		{name: "an outage, nothing more in the guide", limit: "PG", away: 5 * minute, shows: []runningShow{cartoon}, ends: 15 * minute},
		{name: "an outage, a failed read looks like a no", limit: "PG", away: 5 * minute, noise: true, shows: []runningShow{{-hour, 3 * hour, "G"}}},
		{name: "the account's own limit is set", account: 30*minute + 5*time.Second, shows: []runningShow{{-hour, 3 * hour, "R"}}, ends: 30*minute + 5*time.Second, within: minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Now().Truncate(time.Hour)
			clock := newStepClock(start)
			since := func() time.Duration { return clock.Now().Sub(start) }
			away := func() bool { return tc.away > 0 && since() >= tc.away }
			slow := func() bool { return tc.slow > 0 && since() >= tc.slow }
			s := testService(t, Options{Now: clock.Now, Catalog: slowCatalog{slow: slow},
				NewTimer: func(d time.Duration) *time.Timer {
					if d == time.Second || d == runningRulesWait && (slow() || away() && tc.silent) {
						return time.NewTimer(0)
					}
					return clock.NewTimer(d)
				},
				CurrentPlay: func(ctx context.Context, u *core.User, _ bool, _ time.Time) (*core.User, error) {
					current := *u
					switch {
					case slow() && !tc.title:
						<-ctx.Done()
						return nil, core.ErrUnauthorized
					case away() && tc.silent:
						<-ctx.Done()
						return nil, ctx.Err()
					case away() && tc.noise:
						return nil, core.ErrUnauthorized
					case away():
						return nil, refused
					case tc.account > 0 && since() >= tc.account:
						current.MaxContentRating = "PG"
					}
					return &current, nil
				}})
			c := runningChannel(t, s, "http://provider.invalid", tc.unrated, start, tc.shows...)
			if tc.title {
				var err error
				c, err = s.SaveChannel(t.Context(), Channel{ID: "film", Number: "2", Name: "Film", Kind: "virtual", Enabled: true, Epoch: start, Items: []Item{{Key: core.MovieKey(1), Title: "Film", DurationMS: (3 * hour).Milliseconds(), Rating: "G"}}})
				if err != nil {
					t.Fatal(err)
				}
			}
			if tc.rating != "" {
				c.Rating = tc.rating
				var err error
				if c, err = s.SaveChannel(t.Context(), c); err != nil {
					t.Fatal(err)
				}
			}
			u := &core.User{ID: 2}
			if tc.own {
				u.MaxContentRating = tc.limit
			} else if tc.limit != "" {
				if err := s.SavePolicy(t.Context(), Policy{UserID: u.ID, MaxRating: tc.limit}); err != nil {
					t.Fatal(err)
				}
			}
			ss := &session{info: SessionInfo{ID: "viewer", UserID: u.ID, Channel: c}}
			view, err := s.mayWatch(t.Context(), ss, u)
			if err != nil {
				t.Fatalf("refused at the start: %v", err)
			}
			r := &runningRules{s: s, ss: ss, u: u, view: view, last: view.programme, asked: start, ping: func(context.Context) error {
				if away() {
					return refused
				}
				return nil
			}}
			if view.limited {
				r.asked = time.Time{}
			}
			ended, looks := never, 0
			for since() < 2*hour {
				ctx := t.Context()
				if away() && tc.own {
					// No read works, from the database or not.
					var cancel context.CancelFunc
					ctx, cancel = context.WithCancel(ctx)
					cancel()
				}
				if away() && tc.lost {
					s.forgetSourceAuth(c.SourceID)
					s.authCache.mu.Lock()
					s.authCache.unreadable = map[string]unreadableSource{c.SourceID: {err: refused, until: start.Add(never)}}
					s.authCache.mu.Unlock()
				}
				if !r.look(ctx) {
					ended = since()
					break
				}
				if looks++; looks > 200 {
					t.Fatal("it is looked at too often")
				}
				clock.Set(r.next(clock.Now()))
			}
			want := tc.ends
			if want == 0 {
				want = never
			}
			if ended < want || ended > want+tc.within {
				t.Errorf("ended after %v, want %v", ended, want)
			}
		})
	}
}

// longHTTP is the one long answer a converter gives, until its reader leaves.
type longHTTP struct {
	*fakeHLS
	begun chan struct{}
	once  sync.Once
}

func (h *longHTTP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, _ = w.Write([]byte("live"))
	h.once.Do(func() { close(h.begun) })
	<-r.Context().Done()
}

type longTranscoder struct {
	fakeTranscoder
	long *longHTTP
}

func (f *longTranscoder) StartHLS(ctx context.Context, r core.HLSRequest) (core.HLSSession, error) {
	if r.Protocol == core.ProtocolHTTP {
		return f.long, nil
	}
	return f.fakeTranscoder.StartHLS(ctx, r)
}

// Both long answers end with a no, and with nothing else.
func TestALongAnswerFollowsTheRules(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp2t")
		for i := 0; ; i++ {
			if _, err := fmt.Fprintf(w, "PKT\x00%04d", i); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(2 * time.Millisecond):
			}
		}
	}))
	defer up.Close()
	for _, tc := range []struct {
		name    string
		limit   string
		taken   bool // the channel is taken away while it runs
		leaves  bool // the viewer leaves in the middle of a question
		answers []string
		ends    bool
	}{
		{name: "with a limit", limit: "PG", answers: []string{"stream.ts", "http"}, ends: true},
		{name: "without one", answers: []string{"stream.ts", "http"}},
		{name: "the channel is taken away", taken: true, answers: []string{"http"}, ends: true},
		{name: "the viewer leaves", limit: "PG", leaves: true, answers: []string{"http"}},
	} {
		for _, answer := range tc.answers {
			t.Run(tc.name+", "+answer, func(t *testing.T) {
				start := time.Now().Truncate(time.Hour)
				clock := newStepClock(start)
				var questions atomic.Int64
				asked := make(chan struct{}) // the viewer leaves then
				var leaving atomic.Bool
				long := &longHTTP{fakeHLS: &fakeHLS{id: "long"}, begun: make(chan struct{})}
				s := testService(t, Options{Transcoder: &longTranscoder{long: long}, HTTPClient: up.Client(), Now: clock.Now,
					NewTimer: func(d time.Duration) *time.Timer {
						if d == time.Second {
							return time.NewTimer(0) // before a no is asked again
						}
						return clock.NewTimer(d)
					},
					CurrentPlay: func(ctx context.Context, u *core.User, _ bool, _ time.Time) (*core.User, error) {
						if leaving.CompareAndSwap(true, false) {
							close(asked)
							<-ctx.Done()
							return nil, core.ErrUnauthorized // a read that was cut off
						}
						questions.Add(1)
						return u, nil
					}})
				next := "R"
				if tc.leaves {
					next = "G"
				}
				c := runningChannel(t, s, up.URL, "", start, runningShow{-time.Hour, 10 * time.Minute, "G"}, runningShow{10 * time.Minute, time.Hour, next}, runningShow{time.Hour, 3 * time.Hour, "G"})
				u := &core.User{ID: 2}
				if tc.limit != "" {
					if err := s.SavePolicy(t.Context(), Policy{UserID: u.ID, MaxRating: tc.limit}); err != nil {
						t.Fatal(err)
					}
				}
				tune := func() (SessionInfo, error) {
					return s.Tune(t.Context(), u, c.ID, core.ClientCaps{ClientID: "player", HLSContainers: []string{"mpegts"}})
				}
				info, err := tune()
				if err != nil {
					t.Fatal(err)
				}
				out, done := newContinuousNotifyWriter(), make(chan struct{})
				watching, leave := context.WithCancel(t.Context())
				defer leave()
				go func() {
					defer close(done)
					r := httptest.NewRequest(http.MethodGet, "/"+answer, nil).WithContext(watching)
					if answer == "http" {
						_ = s.ServeHTTP(out, r, info.ID, u)
					} else {
						s.ServeContinuous(out, r, info.ID, u)
					}
				}()
				begun := long.begun
				if answer != "http" {
					begun = out.written
				}
				wait := func(what string, c <-chan struct{}) {
					t.Helper()
					select {
					case <-c:
					case <-time.After(time.Minute):
						t.Fatal(what)
					}
				}
				until := func(what string, ok func() bool) {
					t.Helper()
					for range 6000 {
						if ok() {
							return
						}
						time.Sleep(10 * time.Millisecond)
					}
					t.Fatal(what)
				}
				running := func() *session {
					s.mu.Lock()
					defer s.mu.Unlock()
					return s.sessions[info.ID]
				}
				there := func() bool { return running() != nil }
				wait("no picture", begun)
				if tc.limit != "" {
					until("the guide was not read", func() bool { return questions.Load() > 0 })
				}
				if tc.taken {
					c.Enabled = false
					if _, err := s.SaveChannel(t.Context(), c); err != nil {
						t.Fatal(err)
					}
				}
				leaving.Store(tc.leaves)
				before := questions.Load()
				ended := func() bool {
					select {
					case <-done:
						return true
					default:
						return false
					}
				}
				// The clock goes on until something has happened, at most to the
				// middle of the second programme.
				run := func(what string, ok func() bool) {
					t.Helper()
					for at := 5 * time.Second; at < 50*time.Minute; at += time.Second {
						if ok() {
							return
						}
						clock.Set(start.Add(at))
						if ss := running(); ss != nil {
							s.touchMedia(ss)
						}
						time.Sleep(5 * time.Millisecond)
					}
					until(what, ok)
				}
				if tc.leaves {
					run("no question", func() bool {
						select {
						case <-asked:
							return true
						default:
							return false
						}
					})
					leave()
				}
				if tc.leaves {
					wait("the answer goes on without its viewer", done)
					for range 20 { // nothing ends the session behind the viewer's back
						if !there() {
							t.Fatal("whoever left was taken for refused")
						}
						time.Sleep(10 * time.Millisecond)
					}
					return
				}
				if !tc.ends {
					if answer == "http" {
						run("not asked again", func() bool { return questions.Load() > before })
					} else {
						run("the clock stands still", func() bool { return clock.Now().Sub(start) > 12*time.Minute })
					}
					if ended() || !there() {
						t.Fatal("the picture ended")
					}
					return
				}
				run("the picture goes on", ended)
				until("the session is still there", func() bool { return !there() })
				if _, err := tune(); err == nil {
					t.Fatal("a new press plays what is not allowed")
				}
				if !tc.taken {
					clock.Set(start.Add(61 * time.Minute))
					if _, err := tune(); err != nil {
						t.Fatalf("a new press for the programme after it: %v", err)
					}
				}
			})
		}
	}
}
