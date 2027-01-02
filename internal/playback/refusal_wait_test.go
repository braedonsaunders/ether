package playback

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
)

// refusingSource is a file whose server refuses reads from an offset on, a
// number of times, and names when to come back.
type refusingSource struct {
	core.MediaSource
	from    int64
	left    *atomic.Int32
	refused *atomic.Int32
	until   func() time.Time
}

func (refusingSource) RetryDirectPlay() bool { return false } // its host is paused

func (s refusingSource) ReadAt(p []byte, off int64) (int, error) {
	return s.ReadAtContext(context.Background(), p, off)
}

func (s refusingSource) ReadAtContext(_ context.Context, p []byte, off int64) (int, error) {
	if off+int64(len(p)) > s.from && s.left.Add(-1) >= 0 {
		s.refused.Add(1)
		return 0, &core.SourceCooldownError{Account: "fixture", Until: s.until(), Cause: errRefusedFixture}
	}
	return s.MediaSource.ReadAt(p, off)
}

var errRefusedFixture = joined{core.ErrSourceUnavailable, debrid.ErrRateLimited}

type joined []error

func (joined) Error() string     { return "refused" }
func (j joined) Unwrap() []error { return j }

type refusalCase struct {
	h       *harness
	s       *session
	g       *generation
	refused *atomic.Int32
}

func newRefusal(t *testing.T, copies int, times int32, wait time.Duration) refusalCase {
	t.Helper()
	releases, ids := []*fakeRelease{mkv("A", 200_000, 100*time.Second)}, []string{"A"}
	if copies > 1 {
		releases, ids = append(releases, mkv("B", 200_000, 100*time.Second)), append(ids, "B")
	}
	h := newHarness(t, releases, ids)
	ps := h.prepare(owner, movieKey, "refused")
	s := h.m.lookup(ps.ID)
	g := s.current()
	<-g.indexReady
	c := refusalCase{h: h, s: s, g: g, refused: new(atomic.Int32)}
	left := new(atomic.Int32)
	left.Store(times)
	g.src = refusingSource{MediaSource: g.src, from: 120_000, left: left, refused: c.refused,
		until: func() time.Time { return h.clock.Now().Add(wait) }}
	return c
}

func (c refusalCase) alive() bool {
	_, ok := c.h.m.Session(c.s.id)
	return ok
}

// The only copy of a film: its server refuses one read for a moment. The film
// goes on, and the player gets every byte.
func TestOnlyCopyOutlastsRefusal(t *testing.T) {
	c := newRefusal(t, 1, 2, 100*time.Millisecond)
	c.h.m.SetDecision(c.s.id, core.Decision{Kind: core.DecisionDirectPlay})
	var told []bool
	ctx := core.WithSourceWait(t.Context(), func(waiting bool) { told = append(told, waiting) })
	var body bytes.Buffer
	if err := c.h.m.streamClient(ctx, &body, c.s, 0, 200_000); err != nil {
		t.Fatalf("the film stopped after %d bytes: %v", body.Len(), err)
	}
	if !slices.Equal(told, []bool{true, false, true, false}) {
		t.Errorf("the app was told %v", told)
	}
	if !bytes.Equal(body.Bytes(), expected("A", 0, 200_000)) || !c.alive() || c.refused.Load() != 2 {
		t.Fatalf("%d bytes, alive=%v, refused %d times", body.Len(), c.alive(), c.refused.Load())
	}
	if err := c.g.sourceFailure(); err != nil {
		t.Fatalf("the refusal still counts after it is over: %v", err)
	}
}

func TestRefusalThatIsNotWaitedOut(t *testing.T) {
	for _, tc := range []struct {
		name   string
		copies int
		times  int32
		wait   time.Duration
	}{
		{"another copy", 2, 1, 5 * time.Second},
		{"too long", 1, 1, 2 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newRefusal(t, tc.copies, tc.times, tc.wait)
			c.h.m.SetDecision(c.s.id, core.Decision{Kind: core.DecisionDirectPlay})
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			var body bytes.Buffer
			err := c.h.m.streamClient(ctx, &body, c.s, 0, 200_000)
			if err == nil || ctx.Err() != nil || body.Len() != 120_000 && body.Len() > 120_000 {
				t.Fatalf("%d bytes, %v, still waiting: %v", body.Len(), err, ctx.Err())
			}
			if c.alive() != (tc.copies > 1) {
				t.Fatalf("session alive=%v", c.alive())
			}
			if tries := c.refused.Load(); tries > quickRefusalTries+1 {
				t.Fatalf("asked %d times", tries)
			}
		})
	}
}

// A server that refuses again and again: how often it is asked, how often another copy
// is looked for, and when the film ends or goes on.
func TestRefusalWaitsHaveAnEnd(t *testing.T) {
	const unnamed = 30 * time.Second // Ether asks such a server again after this
	for _, tc := range []struct {
		name          string
		limit         time.Duration
		over          time.Duration // the lockout
		each          time.Duration // the time that is named, or assumed
		look          time.Duration // what a look for another copy takes
		goesOn        bool
		asked, looked int
	}{
		{"59 s without a time", maxRefusalWait, 59 * time.Second, unnamed, 0, true, 3, 2},
		{"61 s without a time", maxRefusalWait, 61 * time.Second, unnamed, 0, false, 3, 2},
		{"a minute named", maxRefusalWait, time.Minute, time.Minute, 0, true, 2, 1},
		{"5 s named, always", maxRefusalWait, time.Hour, 5 * time.Second, 0, false, 16, 3},
		{"at once, always", maxRefusalWait, time.Hour, 0, 0, false, 19, 3},
		{"slow looks count too", maxRefusalWait, time.Hour, 5 * time.Second, 20 * time.Second, false, 6, 3},
		{"a converter", maxEncoderSilence, time.Hour, 5 * time.Second, 0, false, 6, 1},
		{"a converter without a time", maxEncoderSilence, time.Hour, unnamed, 0, false, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			began := time.Unix(1e9, 0)
			now, asked, looked := began, 0, 0
			g, w := new(generation), refusalWait{limit: tc.limit}
			goesOn := false
			for {
				asked++
				if goesOn = now.Sub(began) >= tc.over; goesOn {
					break
				}
				refusal := &core.SourceCooldownError{Account: "fixture", Until: now.Add(tc.each), Cause: errRefusedFixture}
				wait, waits := w.allows(now, refusal)
				if waits && g.looksForAnother(now) {
					looked++
					now = now.Add(tc.look)
					wait, waits = w.allows(now, refusal)
				}
				if !waits {
					break
				}
				now = now.Add(wait)
				w.tries++
			}
			if goesOn != tc.goesOn || asked != tc.asked || looked != tc.looked || now.Sub(began) > tc.limit+tc.look {
				t.Errorf("goes on %v after %v, asked %d times, looked %d times", goesOn, now.Sub(began), asked, looked)
			}
		})
	}
}

// Every look opens the copies that failed before once more.
func TestRefusalLooksOnceForAnotherCopy(t *testing.T) {
	c := newRefusal(t, 1, 3, 10*time.Millisecond)
	c.h.m.SetDecision(c.s.id, core.Decision{Kind: core.DecisionDirectPlay})
	calls := func() int {
		c.h.resolver.mu.Lock()
		defer c.h.resolver.mu.Unlock()
		return c.h.resolver.calls
	}
	resolved := calls()
	var body bytes.Buffer
	if err := c.h.m.streamClient(t.Context(), &body, c.s, 0, 200_000); err != nil || body.Len() != 200_000 {
		t.Fatalf("%d bytes, %v", body.Len(), err)
	}
	if looks := calls() - resolved; looks != 1 || c.refused.Load() != 3 {
		t.Fatalf("looked %d times for another copy during %d refusals", looks, c.refused.Load())
	}
}

// A read that failed just before the refusal has armed the end of the film.
func TestRefusalWaitHasItsOwnEnd(t *testing.T) {
	c := newRefusal(t, 1, 1, 400*time.Millisecond)
	c.h.m.SetDecision(c.s.id, core.Decision{Kind: core.DecisionDirectPlay})
	c.h.m.limitDirectRetryAfter(c.s, c.g, 0, 100*time.Millisecond)
	var body bytes.Buffer
	if err := c.h.m.streamClient(t.Context(), &body, c.s, 119_000, 81_000); err != nil || body.Len() != 81_000 || !c.alive() {
		t.Fatalf("%d bytes, %v, alive=%v", body.Len(), err, c.alive())
	}
}

// An app gives up on a quiet response and asks again, from a place that is still here.
// That gives the copy no new time: the film ends once, with its message.
func TestRefusalEndsForAnAppThatAsksAgain(t *testing.T) {
	c := newRefusal(t, 1, 1000, 30*time.Second)
	c.h.m.SetDecision(c.s.id, core.Decision{Kind: core.DecisionDirectPlay})
	for asked, waited := 1, time.Duration(0); ; asked, waited = asked+1, waited+20*time.Second {
		ctx, leave := context.WithCancel(t.Context())
		waits := false
		ctx = core.WithSourceWait(ctx, func(waiting bool) {
			if waiting {
				waits = true
				leave()
			}
		})
		err := c.h.m.streamClient(ctx, io.Discard, c.s, 110_000, 90_000)
		leave()
		if !waits {
			if waited != time.Minute || !errors.Is(err, errEndResponse) || c.alive() {
				t.Fatalf("request %d after %v: %v, alive=%v", asked, waited, err, c.alive())
			}
			return
		}
		if !c.alive() || waited > time.Minute {
			t.Fatalf("request %d after %v: alive=%v", asked, waited, c.alive())
		}
		c.h.clock.Advance(20 * time.Second)
	}
}

// The app was refused at two places and dropped the later one. The film went on at the
// first, so the next refusal is a new one.
func TestRefusalOfADroppedPlaceIsOver(t *testing.T) {
	c := newRefusal(t, 1, 2, 10*time.Millisecond)
	c.h.m.SetDecision(c.s.id, core.Decision{Kind: core.DecisionDirectPlay})
	c.g.refused(199_000, c.h.clock.Now(), false)
	if err := c.h.m.streamClient(t.Context(), io.Discard, c.s, 110_000, 30_000); err != nil || !c.alive() {
		t.Fatalf("%v, alive=%v", err, c.alive())
	}
	c.h.clock.Advance(70 * time.Second)
	until := c.h.clock.Now().Add(6 * time.Second)
	wait, ok := (&refusalWait{limit: maxRefusalWait, since: c.g.refused(120_000, c.h.clock.Now(), false)}).allows(c.h.clock.Now(),
		&core.SourceCooldownError{Account: "fixture", Until: until, Cause: errRefusedFixture})
	if !ok || wait != 6*time.Second {
		t.Fatalf("a new refusal may wait %v (%v)", wait, ok)
	}
}

// The time that was named is over when the refusal is read: the film asks again.
func TestRefusalThatIsOverAlready(t *testing.T) {
	c := newRefusal(t, 1, 1, -time.Second)
	c.h.m.SetDecision(c.s.id, core.Decision{Kind: core.DecisionDirectPlay})
	c.g.src = overRefusal{c.g.src.(refusingSource)}
	var body bytes.Buffer
	if err := c.h.m.streamClient(t.Context(), &body, c.s, 110_000, 90_000); err != nil || body.Len() != 90_000 || !c.alive() {
		t.Fatalf("%d bytes, %v, alive=%v", body.Len(), err, c.alive())
	}
}

// Another copy is there: the film changes over, however the refusal names its time.
func TestRefusalWithRetryChangesOver(t *testing.T) {
	for _, tc := range []struct {
		name  string
		times int32
		wait  time.Duration
	}{{"30 seconds", 1, 30 * time.Second}, {"always over already", 1000, -time.Second}} {
		t.Run(tc.name, func(t *testing.T) {
			c := newRefusal(t, 2, tc.times, tc.wait)
			c.h.m.SetDecision(c.s.id, core.Decision{Kind: core.DecisionDirectPlay})
			c.g.src = overRefusal{c.g.src.(refusingSource)}
			err := c.h.m.streamClient(t.Context(), io.Discard, c.s, 110_000, 90_000)
			if !errors.Is(err, errEndResponse) || c.s.current() == c.g || !c.alive() || c.refused.Load() > 2 {
				t.Fatalf("%v, changed over=%v, alive=%v, refused %d times", err, c.s.current() != c.g, c.alive(), c.refused.Load())
			}
		})
	}
}

// A server answers with errors and names no time. The response of a film that has begun
// stays open and goes on at the same byte. It ends when the errors don't, or on another
// copy where there is one.
func TestDirectOutageIsWaitedOutInPlace(t *testing.T) {
	for _, tc := range []struct {
		name         string
		copies       int
		outage       time.Duration
		goesOn       bool
		asked, looks int
	}{
		{"40 seconds", 1, 40 * time.Second, true, 11, 1},
		{"70 seconds", 1, 70 * time.Second, true, 17, 2},
		{"for good", 1, time.Hour, false, 18, 3},
		{"another copy", 2, time.Hour, false, 9, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				releases, ids := []*fakeRelease{mkv("A", 200_000, 100*time.Second)}, []string{"A"}
				if tc.copies > 1 {
					releases, ids = append(releases, mkv("B", 200_000, 100*time.Second)), append(ids, "B")
				}
				h := newBubbleHarness(t, releases, ids, ownSource, func(_ *harness, o *Options) { o.Now = time.Now })
				ps := h.prepare(owner, movieKey, "outage")
				s := h.m.lookup(ps.ID)
				g := s.current()
				<-g.indexReady
				h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionDirectPlay})
				src := &erringSource{MediaSource: g.src, from: 120_000, over: time.Now().Add(tc.outage)}
				g.src = src
				calls := h.resolver.callCount()
				began := time.Now()
				var body bytes.Buffer
				err := h.m.streamClient(t.Context(), &body, s, 110_000, 90_000)
				if whole := err == nil && bytes.Equal(body.Bytes(), expected("A", 110_000, 90_000)); whole != tc.goesOn {
					t.Fatalf("%d bytes after %v, %v", body.Len(), time.Since(began), err)
				}
				_, alive := h.m.Session(ps.ID)
				if alive != (tc.goesOn || tc.copies > 1) || tc.copies > 1 && s.current() == g || time.Since(began) > maxRefusalWait {
					t.Fatalf("alive=%v, another copy=%v after %v", alive, s.current() != g, time.Since(began))
				}
				if looks := h.resolver.callCount() - calls; src.asked != tc.asked || looks != tc.looks {
					t.Errorf("asked %d times, looked %d times for another copy", src.asked, looks)
				}
			})
		})
	}
}

// erringSource answers with errors behind a place until its outage is over.
type erringSource struct {
	core.MediaSource
	from  int64
	over  time.Time
	asked int
}

func (*erringSource) RetryDirectPlay() bool { return true }

func (s *erringSource) ReadAt(p []byte, off int64) (int, error) {
	return s.ReadAtContext(context.Background(), p, off)
}

func (s *erringSource) ReadAtContext(_ context.Context, p []byte, off int64) (int, error) {
	if off+int64(len(p)) > s.from && time.Now().Before(s.over) {
		s.asked++
		return 0, core.ErrSourceUnavailable
	}
	return s.MediaSource.ReadAt(p, off)
}

type overRefusal struct{ refusingSource }

func (overRefusal) RetryDirectPlay() bool { return true }

// Nothing of the film has been delivered: a refusal without a time ends it at once.
func TestRefusalBeforeTheFirstPicture(t *testing.T) {
	c := newRefusal(t, 1, 1, 30*time.Second)
	c.h.m.SetDecision(c.s.id, core.Decision{Kind: core.DecisionDirectPlay})
	if err := c.h.m.streamClient(t.Context(), io.Discard, c.s, 120_000, 80_000); !errors.Is(err, errEndResponse) || c.alive() {
		t.Fatalf("%v, alive=%v", err, c.alive())
	}
}

// Closing the player ends the wait.
func TestClosedPlayerEndsRefusalWait(t *testing.T) {
	c := newRefusal(t, 1, 1, 20*time.Second)
	c.h.m.SetDecision(c.s.id, core.Decision{Kind: core.DecisionDirectPlay})
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(200*time.Millisecond, cancel)
	done := make(chan error, 1)
	go func() { done <- c.h.m.streamClient(ctx, io.Discard, c.s, 0, 200_000) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a closed player got its film")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the wait goes on for a closed player")
	}
}

// A converted film: the encoder's input goes on after the refusal, and nothing
// says that playback failed.
func TestEncoderInputOutlastsRefusal(t *testing.T) {
	for _, tc := range []struct {
		name  string
		times int32
		wait  time.Duration
		whole bool
	}{{"short", 2, 100 * time.Millisecond, true}, {"too long", 1, time.Minute, false}} {
		t.Run(tc.name, func(t *testing.T) {
			c := newRefusal(t, 1, tc.times, tc.wait)
			c.h.m.SetDecision(c.s.id, core.Decision{Kind: core.DecisionTranscode})
			r := httptest.NewRequest(http.MethodGet, c.h.m.urlFor(c.g), nil)
			r.SetPathValue("session", c.s.id)
			r.SetPathValue("token", c.g.token)
			w := httptest.NewRecorder()
			c.h.m.serveLoopback(w, r)
			state, ok := c.h.m.Session(c.s.id)
			if whole := bytes.Equal(w.Body.Bytes(), expected("A", 0, 200_000)); whole != tc.whole {
				t.Fatalf("the encoder got %d bytes, whole=%v", w.Body.Len(), whole)
			}
			if tc.whole && (!ok || state.InputFailure != "") || !tc.whole && ok && state.InputFailure == "" {
				t.Fatalf("session %v, failure %q", ok, state.InputFailure)
			}
		})
	}
}

// A film that is under way has pictures in store. One refusal of a moment is waited for,
// even when there is another copy: changing copies would cut the picture. A server that
// refuses again, or for long, is replaced.
func TestEncoderInputKeepsItsCopyThroughABriefRefusal(t *testing.T) {
	for _, tc := range []struct {
		name  string
		times int32
		wait  time.Duration
		looks bool
	}{{"once", 1, 50 * time.Millisecond, false}, {"again", 2, 50 * time.Millisecond, true}, {"long", 1, briefRefusal + time.Second, true}} {
		t.Run(tc.name, func(t *testing.T) {
			c := newRefusal(t, 2, tc.times, tc.wait)
			c.h.m.SetDecision(c.s.id, core.Decision{Kind: core.DecisionTranscode})
			c.h.m.encoderSilence = time.Second
			c.s.mediaBytes.Store(1)
			c.s.sources = newSourceLifetime(1, "plex", "refused")
			scope := inputLease(t, c.h.m, c.s.id, c.s.sources)
			if err := scope.ClaimInput(func(error) {}); err != nil {
				t.Fatal(err)
			}
			input := c.h.m.urlFor(c.g)
			headers, err := scope.HeadersForInput(input)
			if err != nil {
				t.Fatal(err)
			}
			r := httptest.NewRequest(http.MethodGet, input, nil)
			r.SetPathValue("session", c.s.id)
			r.SetPathValue("token", c.g.token)
			for name, value := range headers {
				r.Header.Set(name, value)
			}
			w := httptest.NewRecorder()
			c.h.m.serveLoopback(w, r)
			if looked := c.g.refusalLooked.Load() != 0; looked != tc.looks {
				t.Fatalf("looked for another copy = %v, want %v", looked, tc.looks)
			}
			if !tc.looks && (c.s.current() != c.g || !bytes.Equal(w.Body.Bytes(), expected("A", 0, 200_000))) {
				t.Fatalf("the film left its copy, or got only %d bytes", w.Body.Len())
			}
		})
	}
}

// FFmpeg gives up after 30 seconds of silence and asks again for the rest, twice. A
// refusal of nearly a minute spans three of its requests, and meanwhile its watchers know
// why nothing comes. A server that goes on refusing ends the film.
func TestEncoderInputOutlastsALongRefusal(t *testing.T) {
	for _, goesOn := range []bool{true, false} {
		t.Run(fmt.Sprint(goesOn), func(t *testing.T) {
			c := newRefusal(t, 1, 2, 60*time.Millisecond)
			c.h.m.SetDecision(c.s.id, core.Decision{Kind: core.DecisionTranscode})
			c.h.m.encoderSilence = 25 * time.Millisecond
			c.s.mediaBytes.Store(1)
			c.s.sources = newSourceLifetime(1, "plex", "refused")
			scope := inputLease(t, c.h.m, c.s.id, c.s.sources)
			if err := scope.ClaimInput(func(error) {}); err != nil {
				t.Fatal(err)
			}
			input := c.h.m.urlFor(c.g)
			headers, err := scope.HeadersForInput(input)
			if err != nil {
				t.Fatal(err)
			}
			at := int64(100_000)
			ask := func() string {
				r := httptest.NewRequest(http.MethodGet, input, nil)
				r.SetPathValue("session", c.s.id)
				r.SetPathValue("token", c.g.token)
				r.Header.Set("Range", fmt.Sprintf("bytes=%d-", at))
				for name, value := range headers {
					r.Header.Set(name, value)
				}
				w := httptest.NewRecorder()
				c.h.m.serveLoopback(w, r)
				return w.Body.String()
			}
			for i := range 2 {
				at += int64(len(ask()))
				state, ok := c.h.m.Session(c.s.id)
				if at > 120_000 || !ok || state.InputFailure != "" || !scope.EncoderInputRefused() {
					t.Fatalf("request %d: at %d, session %v %q, waits=%v", i+1, at, ok, state.InputFailure, scope.EncoderInputRefused())
				}
			}
			if !goesOn {
				// A minute later it still refuses.
				c.h.clock.Advance(70 * time.Second)
				src := c.g.src.(refusingSource)
				src.left.Store(1000)
				src.until = func() time.Time { return c.h.clock.Now().Add(30 * time.Second) }
				c.g.src = src
				ask()
				if !scope.EncoderInputGone() || scope.EncoderInputRefused() {
					t.Fatalf("gone=%v, waits=%v", scope.EncoderInputGone(), scope.EncoderInputRefused())
				}
				return
			}
			if body := ask(); body != string(expected("A", at, 200_000-at)) || c.refused.Load() != 2 || scope.EncoderInputRefused() {
				t.Fatalf("the third request got %d bytes after %d refusals", len(body), c.refused.Load())
			}
		})
	}
}

// refusingFor is a server that refuses for a while, with a time or without one, as
// FFmpeg's reader meets it: the picture comes after the first request has begun.
type refusingFor struct {
	core.MediaSource
	s     *session
	over  time.Time
	named bool
}

func (r *refusingFor) RetryDirectPlay() bool { return !r.named }

func (r *refusingFor) ReadAt(p []byte, off int64) (int, error) {
	return r.ReadAtContext(context.Background(), p, off)
}

func (r *refusingFor) ReadAtContext(_ context.Context, p []byte, off int64) (int, error) {
	if !time.Now().Before(r.over) {
		return r.MediaSource.ReadAt(p, off)
	}
	if stored := 120_000 - off; stored > 0 {
		return r.MediaSource.ReadAt(p[:min(int64(len(p)), stored)], off)
	}
	r.s.mediaBytes.Store(1)
	if r.named {
		return 0, &core.SourceCooldownError{Account: "fixture", Until: time.Now().Add(5 * time.Second), Cause: errRefusedFixture}
	}
	return 0, core.ErrSourceUnavailable
}

// A converted film whose only server refuses for nearly a minute goes on, in the same
// encoder, and is nowhere called failed. When the server stays away it ends: what was
// stored before the refused place doesn't begin the wait anew, nor does another encoder.
func TestEncoderOutlastsAServerThatIsAway(t *testing.T) {
	for _, tc := range []struct {
		name   string
		named  bool
		away   time.Duration
		goesOn bool
		jumps  bool
		found  bool // by the last search
	}{{"errors", false, 55 * time.Second, true, false, false}, {"a named time", true, 55 * time.Second, true, false, false}, {"after a jump back", false, 55 * time.Second, true, true, false},
		{"errors for good", false, time.Hour, false, false, false}, {"a named time for good", true, time.Hour, false, false, false}, {"another copy at last", false, time.Hour, false, false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newBubbleHarness(t, []*fakeRelease{mkv("A", 200_000, 100*time.Second)}, []string{"A"},
					func(_ *harness, o *Options) { o.Now, o.SpeedCheckInterval = time.Now, time.Hour })
				ps := h.prepare(owner, movieKey, "away")
				s := h.m.lookup(ps.ID)
				g := s.current()
				<-g.indexReady
				h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionTranscode})
				var failures, told atomic.Int32
				defer h.m.Subscribe(func(ev Event) {
					if ev.Kind == "error" || ev.Kind == "input_failure" {
						failures.Add(1)
					}
					if ev.Kind == "stop" && !tc.goesOn && !tc.found && told.Load() == 0 {
						t.Error("the film is stopped before its failure is told")
					}
					if ev.Kind == "error" {
						told.Add(1)
						if o := ev.Session.AttemptOutcome; o.State != core.AttemptFailed || o.Code != "source_unavailable" || ev.Error == "" {
							t.Errorf("the failure is told as %s %q", o.State, o.Code)
						}
					}
				})()
				s.sources = newSourceLifetime(1, "plex", "away")
				began := time.Now()
				g.src = &refusingFor{MediaSource: g.src, s: s, over: began.Add(tc.away), named: tc.named}
				at, film := int64(0), new(bytes.Buffer)
				// encoder asks for its input three times without new bytes, as FFmpeg does.
				var scope *encoderInputScope
				encoder := func() {
					scope = inputLease(t, h.m, ps.ID, s.sources)
					if err := scope.ClaimInput(func(error) {}); err != nil {
						t.Fatal(err)
					}
					defer scope.SealInput()
					input := h.m.urlFor(g)
					headers, err := scope.HeadersForInput(input)
					if err != nil {
						t.Fatal(err)
					}
					for tries := 0; tries < 3 && at < 200_000; tries++ {
						from := max(0, at-20_000) // stored
						r := httptest.NewRequest(http.MethodGet, input, nil)
						r.SetPathValue("session", ps.ID)
						r.SetPathValue("token", g.token)
						r.Header.Set("Range", fmt.Sprintf("bytes=%d-", from))
						for name, value := range headers {
							r.Header.Set(name, value)
						}
						asked := time.Now()
						w := httptest.NewRecorder()
						h.m.serveLoopback(w, r)
						if silent := time.Since(asked); silent >= 30*time.Second {
							t.Errorf("FFmpeg waited for %v and gave up by itself", silent)
						}
						if got := from + int64(w.Body.Len()); got > at {
							film.Write(w.Body.Bytes()[at-from:])
							at, tries = got, -1
						} else if tc.goesOn && !scope.EncoderInputRefused() {
							t.Error("the encoder's watchers don't know why nothing comes")
						}
					}
					if scope.EncoderInputGone() == tc.goesOn {
						t.Errorf("the encoder's input is gone: %v", !tc.goesOn)
					}
				}
				if tc.jumps {
					// Refused further on, too, at a place that isn't played any more.
					g.refused(1_000_000, time.Now(), true)
				}
				encoder()
				if whole := bytes.Equal(film.Bytes(), expected("A", 0, 200_000)); whole != tc.goesOn {
					t.Fatalf("%d bytes after %v", film.Len(), time.Since(began))
				}
				for g.backgroundFailover.Load() {
					time.Sleep(time.Second)
				}
				if failures.Load() != 0 {
					t.Fatalf("called failed %d times before the player has missed anything", failures.Load())
				}
				if tc.goesOn {
					scope.EncoderInputMissed() // nothing is missing
					synctest.Wait()
					if told.Load() != 0 {
						t.Fatal("a film that goes on is called failed")
					}
					g.mu.Lock()
					defer g.mu.Unlock()
					if !g.refusal.since.IsZero() {
						t.Fatal("the next refusal would count from this one")
					}
					return
				}
				if took := time.Since(began); took < 60*time.Second || took > 90*time.Second {
					t.Fatalf("the film ended after %v", took)
				}
				again := time.Now()
				encoder()
				if took := time.Since(again); took > 10*time.Second {
					t.Fatalf("the next encoder waited for %v again", took)
				}
				for g.backgroundFailover.Load() {
					time.Sleep(time.Second)
				}
				// The last search is still running when the player misses the piece.
				g.backgroundFailover.Store(true)
				scope.EncoderInputMissed()
				scope.EncoderInputMissed()
				time.Sleep(time.Second)
				if told.Load() != 0 {
					t.Fatal("told while another copy is still looked for")
				}
				if tc.found {
					g.backgroundFailover.Store(false)
					s.mu.Lock()
					s.cur = &generation{sess: s}
					s.mu.Unlock()
					time.Sleep(time.Second)
					n := told.Load()
					s.mu.Lock()
					s.cur = g
					s.mu.Unlock()
					if n != 0 {
						t.Fatal("a film that goes on with another copy is called failed")
					}
					return
				}
				if tc.named { // the app closes at once
					h.m.Stop(ps.ID)
				}
				g.backgroundFailover.Store(false)
				time.Sleep(time.Second)
				if n := told.Load(); n != 1 || failures.Load() != 1 {
					t.Fatalf("the failure is told %d times, %d in all", n, failures.Load())
				}
			})
		})
	}
}

// The wait has run out; then the server is back and the player has jumped.
func TestServerThatIsBackAfterAJumpIsNotGone(t *testing.T) {
	for _, place := range []int64{120_000, 130_000} {
		t.Run(fmt.Sprint(place), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newBubbleHarness(t, []*fakeRelease{mkv("A", 200_000, 100*time.Second)}, []string{"A"},
					func(_ *harness, o *Options) { o.Now, o.SpeedCheckInterval = time.Now, time.Hour })
				ps := h.prepare(owner, movieKey, "away")
				s := h.m.lookup(ps.ID)
				g := s.current()
				<-g.indexReady
				h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionTranscode})
				s.sources = newSourceLifetime(1, "plex", "away")
				g.src = &refusingFor{MediaSource: g.src, s: s, over: time.Now().Add(100 * time.Second)}
				scope := inputLease(t, h.m, ps.ID, s.sources)
				if err := scope.ClaimInput(func(error) {}); err != nil {
					t.Fatal(err)
				}
				defer scope.SealInput()
				input := h.m.urlFor(g)
				headers, _ := scope.HeadersForInput(input)
				ask := func(at int64) int {
					r := httptest.NewRequest(http.MethodGet, input, nil)
					r.SetPathValue("session", ps.ID)
					r.SetPathValue("token", g.token)
					r.Header.Set("Range", fmt.Sprintf("bytes=%d-", at))
					for n, v := range headers {
						r.Header.Set(n, v)
					}
					w := httptest.NewRecorder()
					h.m.serveLoopback(w, r)
					return w.Body.Len()
				}
				for range 4 {
					ask(100_000)
				}
				for g.backgroundFailover.Load() {
					time.Sleep(time.Second)
				}
				if !scope.EncoderInputGone() {
					t.Fatal("not gone")
				}
				time.Sleep(60 * time.Second)
				if n := ask(place); n == 0 || scope.EncoderInputGone() {
					t.Errorf("%d bytes, and the input is gone: %v", n, scope.EncoderInputGone())
				}
			})
		})
	}
}

// A server that refuses isn't slow. The speed check looks for no other copy because of it,
// and so tells no failure of a film that goes on afterwards.
func TestRefusalIsNotASlowSource(t *testing.T) {
	for _, tc := range []string{"refused", "the source asks again by itself", "really slow"} {
		t.Run(tc, func(t *testing.T) {
			h := newHarness(t, []*fakeRelease{mkv("A", 80_000_000, 100*time.Second)}, []string{"A"}, func(_ *harness, o *Options) { speedOpts(o) })
			ps := h.prepare(owner, movieKey, "slow")
			s := h.m.lookup(ps.ID)
			g := s.current()
			<-g.indexReady
			g.src = asksAgain{g.src, tc == "the source asks again by itself"}
			h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionTranscode})
			h.tr.addHLS(ps.ID)
			var failures atomic.Int32
			defer h.m.Subscribe(func(ev Event) {
				if ev.Kind == "error" {
					failures.Add(1)
				}
			})()
			for range 4 {
				h.clock.Advance(2 * time.Second)
				if tc == "refused" {
					g.refused(120_000, h.clock.Now(), true)
				}
				feedFetches(s, 10, 64<<10, 200*time.Millisecond, h.clock.Now())
				h.m.checkSpeeds()
				eventually(t, "the end of the search", func() bool { return !g.backgroundFailover.Load() })
			}
			s.mu.Lock()
			looked := s.downMisses > 0
			s.mu.Unlock()
			if looked != (tc == "really slow") {
				t.Fatalf("a better copy was looked for: %v", looked)
			}
			if n := failures.Load(); n != 0 {
				t.Fatalf("%d failures told while the film goes on", n)
			}
		})
	}
}

type asksAgain struct {
	core.MediaSource
	refuses bool
}

func (s asksAgain) Refuses() bool { return s.refuses }
