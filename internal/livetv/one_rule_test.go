package livetv

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func (p *strictProvider) endings(paths ...string) (n int) {
	for _, path := range paths {
		_, ended := p.count(path)
		n += ended
	}
	return n
}

// A press that finds its viewer's limit reached and the lines taken ends one channel for
// both, though two were left.
func TestAPressEndsOneChannelForEverythingItLacks(t *testing.T) {
	o, media := strictMedia(t)
	for _, protocol := range []core.Protocol{"m3u", "xtream"} {
		for _, known := range []int{0, 2} {
			t.Run(fmt.Sprintf("%s/known=%d", protocol, known), func(t *testing.T) {
				t.Parallel()
				p := newStrictProvider(t, media, 2, http.StatusForbidden, 0)
				l := newListServer(t, o, p, protocol, known, 2, 0)
				for _, channel := range []string{"C0", "C1"} {
					l.television(channel, "index.m3u8").stop()
				}
				if tv := l.television("C2", "index.m3u8"); tv.status != http.StatusOK || !tv.plays(t) {
					t.Fatal(tv.status, tv.text)
				}
				if n := p.endings("/0.ts", "/1.ts"); n != 1 {
					t.Errorf("%d channels ended", n)
				}
			})
		}
	}
}

// The provider lets fewer in than the owner has stated, and the app closes its old channel
// a moment after the press.
func TestALineThatWasOnlySupposedToBeFree(t *testing.T) {
	o, media := strictMedia(t)
	for _, protocol := range []core.Protocol{"m3u", "xtream"} {
		t.Run(string(protocol), func(t *testing.T) {
			t.Parallel()
			l := newListServer(t, o, newStrictProvider(t, media, 1, http.StatusForbidden, 0), protocol, 2, 0, 0)
			for _, app := range []struct{ old, next, ending string }{{"C0", "C1", "stream.ts"}, {"C2", "C3", "index.m3u8"}} {
				if app.ending == "index.m3u8" { // it doesn't say that it has closed one: only a full account ends that
					c, err := l.s.Channel(t.Context(), strictChannel(t, l.s, app.next))
					if err == nil {
						err = normalizeStreamSources(&c)
					}
					if err != nil {
						t.Fatal(err)
					}
					l.s.recordSourceHealth(c.ID, c.StreamSources[0], nil, true)
				}
				old := l.television(app.old, app.ending)
				time.AfterFunc(300*time.Millisecond, old.stop)
				tv := l.television(app.next, app.ending)
				if t.Logf("%s after %s", app.ending, tv.took.Round(100*time.Millisecond)); tv.status != http.StatusOK {
					t.Error(app.ending, tv.status, tv.text)
				}
				tv.stop()
			}
		})
	}
}

// The provider drops one of two televisions in the second a third one starts. The one that
// was dropped is still watched, and goes on.
func TestATelevisionThatWasDroppedComesBack(t *testing.T) {
	o, media := strictMedia(t)
	for _, protocol := range []core.Protocol{"m3u", "xtream"} {
		t.Run(string(protocol), func(t *testing.T) {
			t.Parallel()
			p := newStrictProvider(t, media, 2, http.StatusForbidden, 0)
			drop := make(chan struct{})
			p.act = func(path string, nth int) string {
				select {
				case <-drop:
					if path == "/0.ts" && nth == 1 {
						return "cut"
					}
				default:
				}
				return ""
			}
			l := newListServer(t, o, p, protocol, 2, 2, 0)
			one, two := l.television("C0", "stream.ts"), l.television("C1", "stream.ts")
			close(drop)
			if third := l.television("C2", "stream.ts"); third.status == http.StatusOK {
				t.Error("a third television plays")
			}
			until(t, "the provider is asked for the channel again", func() bool { asked, _ := p.count("/0.ts"); return asked > 1 })
			if !one.plays(t) || !two.plays(t) {
				t.Error("a television that was watched ended")
			}
		})
	}
}

// One line, and nobody told Ether so. Somebody goes on to a third channel before the
// provider has noticed the end of the first: the turns belong to the last one that closed.
func TestTheTurnsBelongToTheLastClose(t *testing.T) {
	o, media := strictMedia(t)
	for _, status := range []int{http.StatusForbidden, http.StatusOK} { // 200 with a text instead of a picture
		for _, app := range listApps {
			t.Run(fmt.Sprintf("%d/%s/%s", status, app.protocol, app.ending), func(t *testing.T) {
				t.Parallel()
				p := newStrictProvider(t, media, 1, status, 2*time.Second)
				l := newListServer(t, o, p, app.protocol, 0, 0, 0)
				for n, channel := range []string{"C0", "C1", "C2"} {
					tv := l.television(channel, app.ending)
					t.Logf("%s after %s", channel, tv.took.Round(100*time.Millisecond))
					if tv.status != http.StatusOK {
						t.Fatal(n, tv.status, tv.text)
					}
					if n == 1 {
						sleepCtx(t.Context(), 3*time.Second)
					}
					tv.stop()
				}
			})
		}
	}
}

// Two presses at once, and one channel that was left: one of them plays, and the other
// reads why it can't.
func TestTwoPressesAndOneChannelThatWasLeft(t *testing.T) {
	o, media := strictMedia(t)
	for _, protocol := range []core.Protocol{"m3u", "xtream"} {
		for _, limit := range []int{0, 1} {
			t.Run(fmt.Sprintf("%s/limit=%d", protocol, limit), func(t *testing.T) {
				t.Parallel()
				l := newListServer(t, o, newStrictProvider(t, media, 1, http.StatusForbidden, 0), protocol, 1, limit, 0)
				l.television("C0", "index.m3u8").stop()
				both := make(chan *television, 2)
				for _, channel := range []string{"C1", "C2"} {
					go func() { both <- l.television(channel, "index.m3u8") }()
				}
				one, two := <-both, <-both
				if one.status != http.StatusOK {
					one, two = two, one
				}
				if one.status != http.StatusOK || !one.plays(t) || two.status != http.StatusServiceUnavailable || two.text == "" {
					t.Errorf("%d %q, %d %q", one.status, one.text, two.status, two.text)
				}
				t.Logf("%d %q", two.status, two.text)
			})
		}
	}
}

// Of two that wait for the line of somebody else, one wants a channel that is refused
// whatever is free. The other one plays once there is a line, and neither channel has
// failed for it.
func TestARefusedChannelHoldsUpNobodyWhoWaits(t *testing.T) {
	o, media := strictMedia(t)
	p := newStrictProvider(t, media, 1, http.StatusForbidden, 0)
	s := strictService(t, o, p, 0, false)
	other, err := s.Tune(t.Context(), &core.User{ID: 2}, strictChannel(t, s, "C8"), core.ClientCaps{ClientID: "bedroom", HLSContainers: []string{"mpegts"}})
	if err != nil {
		t.Fatal(err)
	}
	watchContinuously(t, s, other.ID, 2)
	channels := []Channel{}
	for _, name := range []string{"C7", "C1"} {
		c, err := s.Channel(t.Context(), strictChannel(t, s, name))
		if err == nil {
			err = normalizeStreamSources(&c)
		}
		if err != nil {
			t.Fatal(err)
		}
		s.recordSourceHealth(c.ID, c.StreamSources[0], nil, true) // it has played before
		channels = append(channels, c)
	}
	p.mu.Lock()
	p.gone = map[string]bool{"/7.ts": true}
	p.mu.Unlock()
	refused := make(chan error, 1)
	go func() {
		_, err := s.Tune(t.Context(), &core.User{ID: 1}, channels[0].ID, strictCaps)
		refused <- err
	}()
	until(t, "the provider refuses it", func() bool { asked, _ := p.count("/7.ts"); return asked > 0 })
	go func() {
		until(t, "a refusal", func() bool { asked, _ := p.count("/1.ts"); return asked > 0 || p.endings("/8.ts") > 0 })
		_ = s.Stop(t.Context(), other.ID, &core.User{ID: 2})
	}()
	if _, err := s.Tune(t.Context(), &core.User{ID: 3}, channels[1].ID, strictCaps); err != nil {
		t.Error("the channel that has a line:", err)
	}
	if err := <-refused; err == nil {
		t.Error("a picture of a channel that is refused")
	}
	for _, c := range channels {
		if n := s.sourceStatus(c.ID, c.StreamSources[0]).Failures; n != 0 {
			t.Errorf("%s has failed %d times", c.Name, n)
		}
	}
}

// The first address of a channel can't be resolved. The turn it had goes to the next
// address of the same start.
func TestAnAddressThatCannotBeResolvedGivesItsTurnOn(t *testing.T) {
	o, media := strictMedia(t)
	p := newStrictProvider(t, media, 1, http.StatusForbidden, time.Second)
	s := strictService(t, o, p, 0, false)
	inner := s.o.HTTPClient.Transport
	s.o.HTTPClient.Transport = lifecycleTransport(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Hostname(), ".invalid") {
			return nil, &net.DNSError{Err: "no such host", Name: r.URL.Hostname(), IsNotFound: true}
		}
		return inner.RoundTrip(r)
	})
	c, err := s.Channel(t.Context(), strictChannel(t, s, "C1"))
	if err == nil {
		err = normalizeStreamSources(&c)
	}
	if err != nil {
		t.Fatal(err)
	}
	lost := c.StreamSources[0]
	lost.ID, lost.Name, lost.URL, lost.AuthSourceID = "lost", "Lost", "http://lost.invalid/1.ts", "p"
	c.StreamSources = append([]StreamSource{lost}, c.StreamSources...)
	if _, err := s.SaveChannel(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"C0", "C1", "C0", "C1"} {
		began := time.Now()
		if _, err := s.Tune(t.Context(), &core.User{ID: 1}, strictChannel(t, s, name), strictCaps); err != nil {
			t.Fatal(name, err)
		}
		t.Logf("%s after %s", name, time.Since(began).Round(100*time.Millisecond))
	}
}

// The last piece of the old channel is still on its way when somebody presses the next one,
// where one stream is allowed. The start waits for it and plays.
func TestAPressWhileTheLastPieceIsOnItsWay(t *testing.T) {
	o, media := strictMedia(t)
	for _, protocol := range []core.Protocol{"xtream", "m3u"} {
		t.Run(string(protocol), func(t *testing.T) {
			t.Parallel()
			o := o
			o.StreamLimit = func(*core.User) int { return 1 }
			s := strictService(t, o, newStrictProvider(t, media, 1, http.StatusForbidden, 0), 1, false)
			old, err := s.Tune(t.Context(), &core.User{ID: 1}, strictChannel(t, s, "C0"), iptvCaps(protocol, "0"))
			if err != nil {
				t.Fatal(err)
			}
			list := httptest.NewRecorder()
			s.ServePlaylist(list, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/index.m3u8", nil), old.ID, &core.User{ID: 1})
			name, n := strings.TrimSpace(list.Body.String()), 0
			if _, err := fmt.Sscanf(name[strings.LastIndex(name, "/")+1:], "%d", &n); err != nil {
				t.Fatal(err, name)
			}
			tv := &slowTelevision{ResponseRecorder: httptest.NewRecorder(), began: make(chan struct{}), goOn: make(chan struct{})}
			go s.ServeRelaySegment(tv, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/piece", nil), old.ID, n, &core.User{ID: 1})
			<-tv.began
			time.AfterFunc(500*time.Millisecond, func() { close(tv.goOn) })
			if _, err := s.Tune(t.Context(), &core.User{ID: 1}, strictChannel(t, s, "C1"), iptvCaps(protocol, "1")); err != nil {
				t.Error(err)
			}
		})
	}
}

// Somebody watches the channel they are recording, and their television takes nothing for a
// while. That is not the recording's trouble.
func TestAViewerWhoHangsHoldsUpNoRecording(t *testing.T) {
	media, stream := strictMedia(t)
	mockDVRFreeSpace(t)
	p := newStrictProvider(t, stream, 1, http.StatusForbidden, 0)
	dir, owner := t.TempDir(), &core.User{ID: 1, IsOwner: true, StreamLimit: 1}
	o := media
	o.Playback = &oneStream{fakePlayback: &fakePlayback{}}
	o.DVR = func() DVRSettings { return DVRSettings{Dir: dir} }
	o.InputUser = func(context.Context) (*core.User, error) { return owner, nil }
	s := strictService(t, o, p, 1, false)
	written, recording := recordsNow(t, s, "C1")
	id := recording()
	caps := iptvCaps("m3u", "C1")
	caps.HLSContainers = []string{"mpegts"}
	info, err := s.Tune(t.Context(), owner, strictChannel(t, s, "C1"), caps)
	if err != nil {
		t.Fatal(err)
	}
	tv := &slowTelevision{ResponseRecorder: httptest.NewRecorder(), began: make(chan struct{}), goOn: make(chan struct{})}
	watching, leave := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.ServeContinuous(tv, httptest.NewRequestWithContext(watching, http.MethodGet, "/stream.ts", nil), info.ID, owner)
	}()
	<-tv.began
	for range 5 {
		size := written()
		waitFor(t, "the recording goes on", func() bool { return written() > size })
		sleepCtx(t.Context(), 2*time.Second)
	}
	if got := recording(); got != id {
		t.Error("the recording was interrupted")
	}
	if asked, ended := p.count("/1.ts"); asked != 1 || ended != 0 {
		t.Errorf("the provider was asked %d times, %d streams ended", asked, ended)
	}
	close(tv.goOn)
	leave()
	<-done
}

// A channel is refused for good. That tells nothing of the account: five lines are stated and
// two in use, or nobody stated a number and the channel never played, or the provider has a
// fault. Whoever presses it ends nobody else's channel, neither a paused nor a silent one.
func TestAChannelThatIsGoneTakesNothingFromOthers(t *testing.T) {
	o, media := strictMedia(t)
	for _, tc := range []struct {
		status, known int
		played        bool
	}{{403, 5, true}, {503, 5, true}, {403, 0, false}, {503, 0, false}, {503, 0, true}, {429, 0, true}} {
		status := tc.status
		t.Run(fmt.Sprintf("%d/stated=%d/played=%t", status, tc.known, tc.played), func(t *testing.T) {
			t.Parallel()
			p := newStrictProvider(t, media, 5, status, 0)
			p.gone = map[string]bool{"/1.ts": true}
			var mute atomic.Bool
			p.act = func(path string, _ int) string {
				if path == "/7.ts" && mute.Load() {
					return "mute"
				}
				return ""
			}
			s := strictService(t, o, p, tc.known, false)
			c, err := s.Channel(t.Context(), strictChannel(t, s, "C1"))
			if err == nil {
				err = normalizeStreamSources(&c)
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.played {
				s.recordSourceHealth(c.ID, c.StreamSources[0], nil, true)
			}
			watch := func(user int64, name string) (string, *session) {
				info, err := s.Tune(t.Context(), &core.User{ID: user}, strictChannel(t, s, name), core.ClientCaps{ClientID: name, HLSContainers: []string{"mpegts"}})
				if err != nil {
					t.Fatal(err)
				}
				s.mu.Lock()
				defer s.mu.Unlock()
				return info.ID, s.sessions[info.ID]
			}
			paused, held := watch(2, "C8")
			silent, ss := watch(3, "C7")
			watchContinuously(t, s, silent, 3)
			go func() { // both apps go on asking, also when Ether ends the answer
				for sleepCtx(t.Context(), 200*time.Millisecond) {
					ss.paused.asked.Store(time.Now().UnixNano())
					held.paused.asked.Store(time.Now().UnixNano())
				}
			}()
			mute.Store(true)
			until(t, "it is silent", func() bool { return ss.owned.tl.silentFor() > 0 })
			ss.owned.tl.mu.Lock()
			ss.owned.tl.recoverySince = ss.owned.tl.now().Add(-time.Hour)
			ss.owned.tl.mu.Unlock()
			for press := range 3 {
				held.pauses()
				began, before := time.Now(), p.asks("/1.ts")
				_, err := s.Tune(t.Context(), &core.User{ID: 1}, c.ID, strictCaps)
				t.Logf("press %d: %s, %d requests, %v", press+1, time.Since(began).Round(100*time.Millisecond), p.asks("/1.ts")-before, err)
				// A first 403 beside a channel in use is only worded as a full account (likelyFull).
				guess := status == 403 && !tc.played
				if err == nil || !(status == 403 && tc.played) && errors.Is(err, ErrProviderBusy) != guess {
					t.Errorf("a channel that is gone: %v", err)
				}
				if n := p.asks("/1.ts") - before; n > 1+len(askAfterClose) {
					t.Errorf("asked %d times", n)
				}
			}
			if !s.Running(paused) || !s.Running(silent) {
				t.Errorf("the paused one goes on: %t, the silent one: %t", s.Running(paused), s.Running(silent))
			}
		})
	}
}

func (p *strictProvider) asks(path string) int { asked, _ := p.count(path); return asked }

// The provider lets fewer in than the owner has stated, and nobody has seen the new channel
// yet: the first refusal can mean that it isn't in the package. Once the old one counts as
// left, the next press has the picture.
func TestTheSecondPressOfANewChannelPlays(t *testing.T) {
	o, media := strictMedia(t)
	for _, protocol := range []core.Protocol{"m3u", "xtream"} {
		t.Run(string(protocol), func(t *testing.T) {
			t.Parallel()
			l := newListServer(t, o, newStrictProvider(t, media, 1, http.StatusForbidden, 0), protocol, 2, 0, 0)
			old := l.television("C0", "index.m3u8")
			old.stop()
			first := l.television("C1", "index.m3u8")
			t.Logf("first press: %d after %s", first.status, first.took.Round(100*time.Millisecond))
			sleepCtx(t.Context(), 10*time.Second)
			second := l.television("C1", "index.m3u8")
			t.Logf("second press: %d after %s", second.status, second.took.Round(100*time.Millisecond))
			if second.status != http.StatusOK {
				t.Error(second.status, second.text)
			}
		})
	}
}

// Nobody stated a number, and the provider says that it is full. A line that is only held ready
// is enough for a press, also where the provider notices its end late: the paused channel of
// somebody else goes on.
func TestASpareLineIsEnough(t *testing.T) {
	for _, lag := range []time.Duration{0, 2 * time.Second, 5 * time.Second} {
		t.Run(lag.String(), func(t *testing.T) {
			t.Parallel()
			o, media := strictMedia(t)
			p := newStrictProvider(t, media, 2, 458, 0)
			s := strictService(t, o, p, 0, false)
			paused := pausedBySomebody(t, s, "C7")
			p.mu.Lock()
			p.taken++ // a piece of another channel, fetched ahead
			p.mu.Unlock()
			defer s.inputRelay.taps.holdSpare("p", func() {
				time.AfterFunc(lag, func() { p.mu.Lock(); p.taken--; p.mu.Unlock() })
				s.inputRelay.taps.noteProviderRelease("p", false, time.Now())
			})()
			if _, err := s.Tune(t.Context(), &core.User{ID: 1}, strictChannel(t, s, "C1"), strictCaps); err != nil {
				t.Error(err)
			}
			if !s.Running(paused) {
				t.Error("the other viewer's channel ended")
			}
		})
	}
}

// pausedBySomebody is a channel whose app asks for the list and takes no picture.
func pausedBySomebody(t *testing.T, s *Service, name string) string {
	t.Helper()
	info, err := s.Tune(t.Context(), &core.User{ID: 2}, strictChannel(t, s, name), core.ClientCaps{ClientID: "bedroom", HLSContainers: []string{"mpegts"}})
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	held := s.sessions[info.ID]
	s.mu.Unlock()
	held.pauses()
	return info.ID
}

func (ss *session) pauses() {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	long := time.Now().Add(-time.Hour)
	ss.mediaStarted, ss.info.StartedAt, ss.readyAt, ss.last, ss.lastControl = true, long, long, long, long
	ss.paused.asked.Store(time.Now().UnixNano())
}

// A television tries a channel of another provider, which has a fault, while something looks
// at the channel it has. That one holds no line of the other provider, and goes on.
func TestAChannelOfAnotherProviderIsNoPlace(t *testing.T) {
	o, media := strictMedia(t)
	p := newStrictProvider(t, media, 9, http.StatusForbidden, 0)
	s := strictService(t, o, p, 0, false)
	info, err := s.Tune(t.Context(), &core.User{ID: 1}, strictChannel(t, s, "C0"), strictCaps)
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	watched := s.sessions[info.ID]
	s.mu.Unlock()
	var look sync.Once
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		look.Do(func() {
			watched.mu.Lock()
			time.AfterFunc(12*time.Second, watched.mu.Unlock)
		})
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer other.Close()
	if _, err := s.ImportSource(t.Context(), Source{ID: "q", Name: "Q", Playlist: "#EXTM3U\n#EXTINF:-1,Other\n" + other.URL + "/1.ts\n"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Tune(t.Context(), &core.User{ID: 1}, strictChannel(t, s, "Other"), strictCaps); err == nil {
		t.Error("a picture from a provider with a fault")
	}
	if !s.Running(info.ID) {
		t.Error("the television lost the channel it had")
	}
}

// The channel a television has can hold the lacking line or one of another provider, and
// something looks at it just now. Until that is known no paused channel of somebody else ends.
func TestAnOldChannelThatIsBusyEndsBeforeAnybodyElses(t *testing.T) {
	o, media := strictMedia(t)
	p := newStrictProvider(t, media, 2, 458, 0)
	s := strictService(t, o, p, 0, false)
	if _, err := s.ImportSource(t.Context(), Source{ID: "q", Name: "Q", Playlist: "#EXTM3U\n#EXTINF:-1,Other\n" + p.URL + "/8.ts\n"}); err != nil {
		t.Fatal(err)
	}
	c, err := s.Channel(t.Context(), strictChannel(t, s, "C0"))
	if err != nil {
		t.Fatal(err)
	}
	c.StreamSources = append(c.StreamSources, StreamSource{ID: "second", Name: "Second", URL: p.URL + "/7.ts", AuthSourceID: "q", Enabled: true})
	if _, err := s.SaveChannel(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	paused := pausedBySomebody(t, s, "C8")
	old, err := s.Tune(t.Context(), &core.User{ID: 1}, c.ID, strictCaps)
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	own := s.sessions[old.ID]
	s.mu.Unlock()
	p.mu.Lock()
	p.no = 0
	p.mu.Unlock()
	own.mu.Lock()
	go func() {
		defer own.mu.Unlock()
		for refused := false; !refused; time.Sleep(time.Millisecond) {
			p.mu.Lock()
			refused = p.no > 0
			p.mu.Unlock()
		}
		time.Sleep(300 * time.Millisecond)
	}()
	if _, err := s.Tune(t.Context(), &core.User{ID: 1}, strictChannel(t, s, "C1"), strictCaps); err != nil {
		t.Error(err)
	}
	if !s.Running(paused) {
		t.Error("the other viewer's paused channel ended")
	}
	if s.Running(old.ID) {
		t.Error("the television still has its old channel")
	}
}

// Nobody stated a number, and the provider refuses a channel that has never played. What a list
// app gets is no "not found", and says what is most likely. The history keeps the answer.
func TestTheWordsOfAFirstRefusal(t *testing.T) {
	o, media := strictMedia(t)
	mockDVRFreeSpace(t)
	for _, protocol := range []core.Protocol{"m3u", "xtream"} {
		for in, text := range map[string]string{
			"another program": "This channel is unavailable right now.",
			// A bare 403 beside a running stream is no proof of a limit, and says so.
			"a viewer":    "The TV provider refused this channel while another stream was running or had just ended. It may allow only so many at once. Try again in a moment.",
			"a recording": "A recording is using the last connection. You can watch this channel when the recording ends or is stopped.",
			"elsewhere":   "This channel is unavailable right now.", // a recording of another provider, whose input is switched off
		} {
			t.Run(string(protocol)+"/"+in, func(t *testing.T) {
				t.Parallel()
				dir, o := t.TempDir(), o
				o.DVR = func() DVRSettings { return DVRSettings{Dir: dir} }
				o.InputUser = func(context.Context) (*core.User, error) { return &core.User{ID: 1, IsOwner: true}, nil }
				var problem atomic.Pointer[string]
				o.ObserveSession = func(p *core.PlaySession, ended bool, _ string) {
					if ended && p.AttemptOutcome.Detail != "" {
						problem.Store(&p.AttemptOutcome.Detail)
					}
				}
				p, q := newStrictProvider(t, media, 1, http.StatusForbidden, 0), newStrictProvider(t, media, 1, http.StatusForbidden, 0)
				l := newListServer(t, o, p, protocol, 0, 0, 0)
				switch in {
				case "another program":
					p.mu.Lock()
					p.taken++
					p.mu.Unlock()
				case "a viewer":
					info, err := l.s.Tune(t.Context(), &core.User{ID: 2}, strictChannel(t, l.s, "C7"), core.ClientCaps{ClientID: "bedroom", HLSContainers: []string{"mpegts"}})
					if err != nil {
						t.Fatal(err)
					}
					watchContinuously(t, l.s, info.ID, 2)
				case "a recording":
					_, session := recordsNow(t, l.s, "C7")
					session()
				case "elsewhere":
					if _, err := l.s.ImportSource(t.Context(), Source{ID: "q", Name: "Q", Playlist: "#EXTM3U\n#EXTINF:-1,Other\n" + q.URL + "/7.ts\n"}); err != nil {
						t.Fatal(err)
					}
					c, err := l.s.Channel(t.Context(), strictChannel(t, l.s, "C1"))
					if err != nil {
						t.Fatal(err)
					}
					c.StreamSources = append(c.StreamSources, StreamSource{ID: "off", Name: "Off", URL: q.URL + "/1.ts", AuthSourceID: "q"})
					if _, err := l.s.SaveChannel(t.Context(), c); err != nil {
						t.Fatal(err)
					}
					_, session := recordsNow(t, l.s, "Other")
					session()
					p.mu.Lock()
					p.taken++
					p.mu.Unlock()
				}
				for _, ending := range []string{"index.m3u8", "stream.ts"} {
					if tv := l.television("C1", ending); tv.status != http.StatusServiceUnavailable || tv.text != text {
						t.Errorf("%s: %d %q", ending, tv.status, tv.text)
					}
				}
				if got := problem.Load(); got == nil || !strings.Contains(*got, "403") {
					t.Errorf("the history has %v", got)
				}
			})
		}
	}
}

// Both lines of a provider are taken, one by somebody who has paused. A television presses a
// channel there, and what it has can be on that provider or on another: it is busy just now.
// While the press waits to see, the other line comes free. That is enough.
func TestALineThatComesFreeWhileThePressLooks(t *testing.T) {
	o, media := strictMedia(t)
	for _, tc := range []struct {
		name                 string
		status, known, asked int
		played, outside      bool
		before               []time.Duration // how long ago the channel was asked for in vain
	}{
		{"number stated, a channel of ours ends", http.StatusForbidden, 2, 0, false, false, nil},
		// Nothing of ours closes, so no turn is due. The one question after the wait is enough.
		{"another program gives it back", 458, 0, 2, false, true, nil},
		{"another program gives it back, 403", http.StatusForbidden, 0, 2, true, true, nil},
		// Then the channel rests, and what the provider said before the wait shows nothing.
		{"another program gives it back, the fifth refusal", 458, 0, 1, false, true, []time.Duration{10, 8, 6, 4}},
		// Here the press starts anew after that wait, sees the rest to its end and asks once more.
		{"the fifth refusal, number stated and not reached", 458, 3, 2, false, true, []time.Duration{10, 8, 6, 4}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p, q := newStrictProvider(t, media, 2, tc.status, 0), newStrictProvider(t, media, 1, http.StatusForbidden, 0)
			s := strictService(t, o, p, tc.known, false)
			s.inputRelay.taps.noteBoot(time.Now().Add(-time.Hour))
			if _, err := s.ImportSource(t.Context(), Source{ID: "q", Name: "Q", MaxConnections: 1, Playlist: "#EXTM3U\n#EXTINF:-1,Other\n" + q.URL + "/1.ts\n"}); err != nil {
				t.Fatal(err)
			}
			c, err := s.Channel(t.Context(), strictChannel(t, s, "Other"))
			if err != nil {
				t.Fatal(err)
			}
			c.StreamSources = append(c.StreamSources, StreamSource{ID: "second", Name: "Second", URL: p.URL + "/2.ts", AuthSourceID: "p", Enabled: true})
			if _, err := s.SaveChannel(t.Context(), c); err != nil {
				t.Fatal(err)
			}
			if tc.played {
				playedOnce(t, s, "C1")
			}
			old, err := s.Tune(t.Context(), &core.User{ID: 1}, c.ID, strictCaps)
			if err != nil {
				t.Fatal(err)
			}
			paused := pausedBySomebody(t, s, "C8")
			if tc.before != nil {
				s.refusedBefore(t, "C1", tc.status, tc.before)
			}
			free := func() { p.mu.Lock(); p.taken--; p.lines = max(p.lines, tc.known); p.mu.Unlock() }
			if tc.outside {
				p.mu.Lock()
				p.taken++
				p.mu.Unlock()
			} else {
				watched, err := s.Tune(t.Context(), &core.User{ID: 3}, strictChannel(t, s, "C7"), core.ClientCaps{ClientID: "kitchen", HLSContainers: []string{"mpegts"}})
				if err != nil {
					t.Fatal(err)
				}
				free = func() {
					if err := s.Stop(context.Background(), watched.ID, &core.User{ID: 3}); err != nil {
						t.Error(err)
					}
				}
			}
			s.mu.Lock()
			own := s.sessions[old.ID]
			s.mu.Unlock()
			own.mu.Lock()
			go func() {
				defer own.mu.Unlock()
				for waits := false; !waits; time.Sleep(time.Millisecond) {
					s.mu.Lock()
					for _, tx := range s.deviceSwitches {
						tx.patience.mu.Lock()
						waits = waits || tx.userID == 1 && tx.patience.on > 0
						tx.patience.mu.Unlock()
					}
					s.mu.Unlock()
				}
				free()
			}()
			if _, err := s.Tune(t.Context(), &core.User{ID: 1}, strictChannel(t, s, "C1"), strictCaps); (err == nil) != (tc.before == nil || tc.known > 0) {
				t.Error(err)
			}
			if !s.Running(paused) {
				t.Error("the paused channel of somebody else ended")
			}
			if n := p.asks("/1.ts"); tc.asked > 0 && n != tc.asked {
				t.Errorf("asked %d times, want %d", n, tc.asked)
			}
			if tc.before == nil {
				return
			}
			// Nor does it go for another channel, whose own provider was never asked.
			if _, err := s.Tune(t.Context(), &core.User{ID: 4}, strictChannel(t, s, "C3"), core.ClientCaps{ClientID: "study", HLSContainers: []string{"mpegts"}}); err != nil || p.asks("/3.ts") == 0 {
				t.Errorf("another channel on the free line, asked %d times: %v", p.asks("/3.ts"), err)
			}
		})
	}
}

// refusedBefore notes openings of a channel that found no line, so many seconds ago.
func (s *Service) refusedBefore(t *testing.T, name string, status int, ago []time.Duration) {
	t.Helper()
	c, err := s.Channel(t.Context(), strictChannel(t, s, name))
	if err == nil {
		err = normalizeStreamSources(&c)
	}
	if err != nil {
		t.Fatal(err)
	}
	now, in := time.Now(), &openings{failed: len(ago), why: providerResponseError(status)}
	for _, ago := range ago {
		in.last = now.Add(-ago * time.Second)
		in.opened = in.last
	}
	s.inputRelay.door.inputs = map[string]*openings{openingKey(c.ID, c.StreamSources[0].ID): in}
}

func playedOnce(t *testing.T, s *Service, name string) {
	t.Helper()
	c, err := s.Channel(t.Context(), strictChannel(t, s, name))
	if err == nil {
		err = normalizeStreamSources(&c)
	}
	if err != nil {
		t.Fatal(err)
	}
	s.recordSourceHealth(c.ID, c.StreamSources[0], nil, true)
}

// The provider states no number and refuses a channel that has never played with a bare 403.
// That proves nothing, so nobody who still asks for something gives way. An app that no longer
// does is watched by nobody: its line goes to the press, also when the provider notices the
// end only after five seconds, and when the app has yet to be silent for long enough.
func TestADeadAppGivesItsLineWithoutProof(t *testing.T) {
	o, media := strictMedia(t)
	for _, tc := range []struct {
		name   string
		silent time.Duration
		plays  bool
	}{
		{"it is paused and asks", 0, false},
		{"it was there a moment ago", goneAfter - 5*time.Second, true}, // the press waits until it is dead
		{"it is dead", goneAfter + time.Second, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newStrictProvider(t, media, 1, http.StatusForbidden, 5*time.Second)
			s := strictService(t, o, p, 0, false)
			s.inputRelay.taps.noteBoot(time.Now().Add(-time.Hour))
			other := pausedBySomebody(t, s, "C8")
			s.mu.Lock()
			held := s.sessions[other]
			s.mu.Unlock()
			c, err := s.Channel(t.Context(), strictChannel(t, s, "C1"))
			if err == nil {
				err = normalizeStreamSources(&c)
			}
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			held.mu.Lock()
			for _, at := range []*time.Time{&held.last, &held.lastControl, &held.readyAt} {
				*at = now.Add(-tc.silent)
			}
			held.paused.asked.Store(now.Add(-tc.silent).UnixNano())
			held.signs.moved.Store(0)
			held.mu.Unlock()
			_, err = s.Tune(t.Context(), &core.User{ID: 1}, c.ID, strictCaps)
			t.Logf("after %s, %d requests: %v", time.Since(now).Round(100*time.Millisecond), p.asks("/1.ts"), err)
			if (err == nil) != tc.plays || s.Running(other) == tc.plays {
				t.Errorf("a picture: %t, the other channel runs: %t", err == nil, s.Running(other))
			}
			if n := p.asks("/1.ts"); n > openingBurst {
				t.Errorf("asked %d times", n)
			}
		})
	}
}

// Two lines, and nobody stated a number: one is an app's that has just gone quiet, the other
// another program's. A press waits until the app counts as gone. If the other line comes free
// before that, or the app asks again, the provider is asked once more, and nobody's channel
// ends without its refusal. What is refused for itself waits for nobody.
func TestAPressWaitsForAnAppThatIsAboutToBeGone(t *testing.T) {
	o, media := strictMedia(t)
	for _, tc := range []struct {
		name        string
		status      int
		frees, asks bool // the other program ends, the app asks again
		plays, ends bool
		before      []time.Duration // how long ago the channel was asked for in vain
	}{
		{"it is gone", http.StatusForbidden, false, false, true, true, nil},
		{"the other line comes free", http.StatusForbidden, true, false, true, false, nil},
		// The press itself is the fifth in vain, and the channel rests. The next one plays.
		{"the other line comes free, the channel rests", http.StatusForbidden, true, false, false, false, []time.Duration{10, 8, 6, 4}},
		{"it asks again", http.StatusForbidden, false, true, false, false, nil},
		{"it asks again, the other line is free", http.StatusForbidden, true, true, true, false, nil},
		{"the provider has a fault", http.StatusServiceUnavailable, false, false, false, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newStrictProvider(t, media, 2, tc.status, 0)
			s := strictService(t, o, p, 0, false)
			s.inputRelay.taps.noteBoot(time.Now().Add(-time.Hour))
			other := pausedBySomebody(t, s, "C8")
			s.mu.Lock()
			held := s.sessions[other]
			s.mu.Unlock()
			p.mu.Lock()
			p.taken++
			p.mu.Unlock()
			quiet := time.Now().Add(-goneAfter + 6*time.Second)
			held.mu.Lock()
			held.last, held.lastControl, held.readyAt = quiet, quiet, quiet
			held.paused.asked.Store(quiet.UnixNano())
			held.signs.moved.Store(0)
			held.mu.Unlock()
			if tc.before != nil {
				s.refusedBefore(t, "C1", tc.status, tc.before)
			}
			go func() {
				until(t, "a refusal", func() bool { return p.asks("/1.ts") > 0 })
				sleepCtx(t.Context(), 2*time.Second)
				if tc.frees {
					p.mu.Lock()
					p.taken--
					p.mu.Unlock()
				}
				if tc.asks {
					held.paused.asked.Store(time.Now().UnixNano())
				}
			}()
			began := time.Now()
			_, err := s.Tune(t.Context(), &core.User{ID: 1}, strictChannel(t, s, "C1"), strictCaps)
			t.Logf("after %s, %d requests: %v", time.Since(began).Round(100*time.Millisecond), p.asks("/1.ts"), err)
			if (err == nil) != tc.plays || s.Running(other) == tc.ends {
				t.Errorf("a picture: %t, the other channel runs: %t", err == nil, s.Running(other))
			}
			if n := p.asks("/1.ts"); n > 1+len(askAfterClose) {
				t.Errorf("asked %d times", n)
			}
			if tc.before == nil {
				return
			}
			if _, err := s.Tune(t.Context(), &core.User{ID: 1}, strictChannel(t, s, "C1"), strictCaps); err != nil || !s.Running(other) || p.asks("/1.ts") != 2 {
				t.Errorf("the next press: %v, the other channel runs: %t, asked %d times", err, s.Running(other), p.asks("/1.ts"))
			}
		})
	}
}

// Five openings in a row found every line taken, and the channel rests. The line is free now.
// Whoever presses waits for the end of the rest, as long as the app does: the provider is
// asked once, when it is due, and there is the picture. An app that opens a channel by its
// link is told at once, unless that end is near.
func TestAPressDuringTheRestWaitsForItsEnd(t *testing.T) {
	o, media := strictMedia(t)
	for _, status := range []int{458, http.StatusForbidden} {
		for _, app := range []string{"copied", "converted", "xtream/index.m3u8", "xtream/stream.ts", "m3u/index.m3u8"} {
			t.Run(fmt.Sprintf("%d/%s", status, app), func(t *testing.T) {
				t.Parallel()
				p := newStrictProvider(t, media, 1, status, 0)
				var s *Service
				var press func() error
				ago := []time.Duration{10, 8, 6, 4, 2}
				if protocol, ending, link := strings.Cut(app, "/"); link {
					ago = []time.Duration{19, 17, 15, 13, 11}
					l := newListServer(t, o, p, core.Protocol(protocol), 1, 0, 0)
					s = l.s
					press = func() error {
						if tv := l.television("C1", ending); tv.status != http.StatusOK {
							return fmt.Errorf("%d %q", tv.status, tv.text)
						}
						return nil
					}
				} else {
					s = strictService(t, o, p, 1, app == "converted")
					press = func() error {
						_, err := s.Tune(t.Context(), &core.User{ID: 1}, strictChannel(t, s, "C1"), strictCaps)
						return err
					}
				}
				s.refusedBefore(t, "C1", status, ago)
				due := time.Now().Add(openingRest - ago[4]*time.Second)
				if err := press(); err != nil {
					t.Error(err)
				}
				if early := time.Until(due); early > 0 {
					t.Errorf("a picture %s before the provider may be asked", early)
				}
				if n := p.asks("/1.ts"); n != 1 {
					t.Errorf("asked %d times", n)
				}
			})
		}
	}
}

// A viewer may have one stream. Their television opens the channel that they are recording,
// and opens it again a moment before it closes the first request. It is still one television
// beside the recording, and shares its place.
func TestTheRecordedChannelIsOpenedAgain(t *testing.T) {
	media, stream := strictMedia(t)
	mockDVRFreeSpace(t)
	for _, app := range listApps {
		for _, known := range []int{0, 1, 2} {
			t.Run(fmt.Sprintf("%s/%s/known=%d", app.protocol, app.ending, known), func(t *testing.T) {
				t.Parallel()
				p := newStrictProvider(t, stream, max(known, 1), http.StatusForbidden, 0)
				dir, owner := t.TempDir(), &core.User{ID: 1, IsOwner: true, StreamLimit: 1}
				o := media
				o.Playback = &oneStream{fakePlayback: &fakePlayback{}}
				o.DVR = func() DVRSettings { return DVRSettings{Dir: dir} }
				o.InputUser = func(context.Context) (*core.User, error) { return owner, nil }
				l := newListServer(t, o, p, app.protocol, known, 1, 0)
				written, recording := recordsNow(t, l.s, "C1")
				id := recording()
				tv := l.television("C1", app.ending)
				for open := range 3 {
					if tv.status != http.StatusOK || !tv.plays(t) {
						t.Fatalf("open %d after %s: %d %q", open+1, tv.took.Round(100*time.Millisecond), tv.status, tv.text)
					}
					t.Logf("open %d after %s", open+1, tv.took.Round(100*time.Millisecond))
					if open < 2 {
						time.AfterFunc(300*time.Millisecond, tv.stop)
						tv = l.television("C1", app.ending)
					}
				}
				size := written()
				waitFor(t, "the recording goes on", func() bool { return written() > size })
				if asked, ended := p.count("/1.ts"); recording() != id || asked != 1 || ended != 0 {
					t.Errorf("the recording was interrupted: %t, asked %d times, %d streams ended", recording() != id, asked, ended)
				}
			})
		}
	}
}

// The same, and the old television is paused: it asks for its list and nothing else, and has
// lent its place meanwhile. Somebody opens the recorded channel beside it and gives up before
// that has a place. The old television goes on with what it had.
func TestAnOpeningThatIsGivenUpTakesNoPlace(t *testing.T) {
	media, stream := strictMedia(t)
	mockDVRFreeSpace(t)
	p := newStrictProvider(t, stream, 2, http.StatusForbidden, 0)
	dir, owner := t.TempDir(), &core.User{ID: 1, IsOwner: true, StreamLimit: 1}
	o := media
	places := &lookedAt{oneStream: &oneStream{fakePlayback: &fakePlayback{}}, looks: func() {}}
	o.Playback = places
	o.DVR = func() DVRSettings { return DVRSettings{Dir: dir} }
	o.InputUser = func(context.Context) (*core.User, error) { return owner, nil }
	s := strictService(t, o, p, 2, false)
	written, recording := recordsNow(t, s, "C1")
	id, channel, caps := recording(), strictChannel(t, s, "C1"), iptvCaps("xtream", "C1")
	info, err := s.Tune(t.Context(), owner, channel, caps)
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	old := s.sessions[info.ID]
	s.mu.Unlock()
	asks := func(serve func(http.ResponseWriter, *http.Request)) int {
		answer := httptest.NewRecorder()
		serve(answer, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
		return answer.Code
	}
	list := func(w http.ResponseWriter, r *http.Request) { s.ServePlaylist(w, r, info.ID, owner) }
	if code := asks(list); code != http.StatusOK {
		t.Fatal(code)
	}
	opening, giveUp := context.WithCancel(t.Context())
	defer giveUp()
	var once sync.Once
	places.looks = func() {
		s.mu.Lock()
		beside := len(s.sessions) == 3 // the second opening has a picture, and looks for a place
		s.mu.Unlock()
		if beside {
			once.Do(func() { // as expireSessions does
				old.mu.Lock()
				old.paused.yielded.Store(true)
				old.reserved = false
				old.mu.Unlock()
				old.endGroup(places)
				giveUp()
			})
		}
	}
	done := make(chan error, 1)
	go func() {
		second := caps
		second.HLSContainers = []string{"mpegts"}
		_, err := s.Tune(opening, owner, channel, second)
		done <- err
	}()
	if err := <-done; err == nil {
		t.Error("the opening that was given up plays")
	}
	if !s.takePlaceBack(old) || !s.Running(info.ID) {
		t.Error("the old television lost its channel")
	}
	for range 2 {
		if code := asks(list); code != http.StatusOK {
			t.Error("the old television is told", code)
		}
	}
	size := written()
	waitFor(t, "the recording goes on", func() bool { return written() > size })
	if recording() != id {
		t.Error("the recording was interrupted")
	}
}

// lookedAt tells when a press looks for a film that its viewer has left.
type lookedAt struct {
	*oneStream
	looks func()
}

func (l *lookedAt) FilmLeavers(int64, string, time.Time) []core.FilmLeaver {
	l.looks()
	return nil
}

func (*lookedAt) EndFilmLeaver(context.Context, string, int64, string, time.Time) bool { return false }
