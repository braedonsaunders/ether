package livetv

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// iptvCaps is an IPTV app that plays a list, as the Xtream and M3U addresses give it. An
// Xtream address has another device name for each channel, an M3U address the same for all.
func iptvCaps(protocol core.Protocol, channel string) core.ClientCaps {
	id := string(protocol) + "-same"
	if protocol == "xtream" {
		id += "-" + channel
	}
	return core.ClientCaps{ClientID: id, ClientIP: "192.0.2.7", Protocol: protocol, VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}, HLSContainers: []string{"mpegts", "mp4"}, MaxHeight: 1080}
}

// playsList asks for the list and its last piece every second, as a player does.
func playsList(ctx context.Context, s *Service, id string, user int64) (stop func()) {
	ctx, stop = context.WithCancel(ctx)
	ask := func() {
		w := httptest.NewRecorder()
		s.ServePlaylist(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/index.m3u8", nil), id, &core.User{ID: user})
		lines := strings.Split(strings.TrimSpace(w.Body.String()), "\n")
		name := lines[len(lines)-1]
		var n int
		if _, err := fmt.Sscanf(name[strings.LastIndex(name, "/")+1:], "%d", &n); err == nil {
			s.ServeRelaySegment(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, http.MethodGet, "/"+name, nil), id, n, &core.User{ID: user})
		}
	}
	ask()
	go func() {
		for sleepCtx(ctx, time.Second) {
			ask()
		}
	}()
	return stop
}

// An IPTV app that plays a list changes the channel without saying so, and looks like
// another television. Once nobody has asked for the old channel for a few seconds, its line
// goes to the new one. A television that is being watched keeps its line.
func TestAnIPTVAppGetsTheLineOfTheChannelItLeft(t *testing.T) {
	o, media := strictMedia(t)
	for _, protocol := range []core.Protocol{"xtream", "m3u"} {
		for _, known := range []int{0, 1} {
			for _, lag := range []time.Duration{0, 5 * time.Second} {
				for _, watched := range []bool{false, true} {
					if watched && lag > 0 {
						continue
					}
					t.Run(fmt.Sprintf("%s/known=%d/lag=%s/watched=%t", protocol, known, lag, watched), func(t *testing.T) {
						t.Parallel()
						p := newStrictProvider(t, media, 1, http.StatusForbidden, lag)
						s := strictService(t, o, p, known, false)
						old, err := s.Tune(t.Context(), &core.User{ID: 1}, strictChannel(t, s, "C0"), iptvCaps(protocol, "0"))
						if err != nil {
							t.Fatal(err)
						}
						stop := playsList(t.Context(), s, old.ID, 1)
						if !watched {
							stop()
						} else {
							defer stop()
						}
						began := time.Now()
						_, err = s.Tune(t.Context(), &core.User{ID: 1}, strictChannel(t, s, "C1"), iptvCaps(protocol, "1"))
						if took := time.Since(began).Round(100 * time.Millisecond); (err == nil) == watched {
							t.Errorf("after %s: %v", took, err)
						} else {
							t.Log("after", took)
						}
						asked, _ := p.count("/1.ts")
						if asked > 1+len(askAfterClose) {
							t.Errorf("asked %d times", asked)
						}
						if _, ended := p.count("/0.ts"); watched && ended != 0 {
							t.Error("the television that was watched lost its line")
						}
					})
				}
			}
		}
	}
}

// Two televisions with the same address play side by side while there are lines.
func TestTwoTelevisionsWithOneAddress(t *testing.T) {
	o, media := strictMedia(t)
	for _, protocol := range []core.Protocol{"xtream", "m3u"} {
		t.Run(string(protocol), func(t *testing.T) {
			p := newStrictProvider(t, media, 2, http.StatusForbidden, 0)
			s := strictService(t, o, p, 2, false)
			for n := range 2 {
				info, err := s.Tune(t.Context(), &core.User{ID: 1}, strictChannel(t, s, fmt.Sprint("C", n)), iptvCaps(protocol, fmt.Sprint(n)))
				if err != nil {
					t.Fatal(err)
				}
				defer playsList(t.Context(), s, info.ID, 1)()
			}
			if _, ended := p.count("/0.ts"); ended != 0 {
				t.Error("the second television ended the first")
			}
			// A third channel finds no line, and takes none from them.
			if _, err := s.Tune(t.Context(), &core.User{ID: 1}, strictChannel(t, s, "C2"), iptvCaps(protocol, "2")); err == nil {
				t.Error("a picture without a line")
			}
			for _, path := range []string{"/0.ts", "/1.ts"} {
				if _, ended := p.count(path); ended != 0 {
					t.Error(path, "ended")
				}
			}
		})
	}
}

// slowTelevision takes the first bytes of what it is sent and nothing more until released.
type slowTelevision struct {
	*httptest.ResponseRecorder
	began, goOn chan struct{}
	once        sync.Once
}

func (w *slowTelevision) Write(b []byte) (int, error) {
	w.once.Do(func() { close(w.began) })
	<-w.goOn
	return w.ResponseRecorder.Write(b)
}

// A television that takes long over one piece asks for nothing meanwhile, and is watched.
func TestAPieceUnderWayIsWatching(t *testing.T) {
	o, media := strictMedia(t)
	for _, protocol := range []core.Protocol{"xtream", "m3u"} {
		t.Run(string(protocol), func(t *testing.T) {
			t.Parallel()
			p := newStrictProvider(t, media, 1, http.StatusForbidden, 0)
			s := strictService(t, o, p, 1, false)
			old, err := s.Tune(t.Context(), &core.User{ID: 1}, strictChannel(t, s, "C0"), iptvCaps(protocol, "0"))
			if err != nil {
				t.Fatal(err)
			}
			w := httptest.NewRecorder()
			s.ServePlaylist(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/index.m3u8", nil), old.ID, &core.User{ID: 1})
			var name string
			var n int
			for line := range strings.Lines(w.Body.String()) {
				if !strings.HasPrefix(line, "#") {
					name = strings.TrimSpace(line)
				}
			}
			if _, err := fmt.Sscanf(name[strings.LastIndex(name, "/")+1:], "%d", &n); err != nil {
				t.Fatal(err, w.Body)
			}
			tv := &slowTelevision{ResponseRecorder: httptest.NewRecorder(), began: make(chan struct{}), goOn: make(chan struct{})}
			done := make(chan struct{})
			go func() {
				defer close(done)
				s.ServeRelaySegment(tv, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/"+name, nil), old.ID, n, &core.User{ID: 1})
			}()
			<-tv.began
			_, err = s.Tune(t.Context(), &core.User{ID: 1}, strictChannel(t, s, "C1"), iptvCaps(protocol, "1"))
			if err == nil {
				t.Error("the other television got the line of one that is watched")
			}
			if _, ended := p.count("/0.ts"); ended != 0 {
				t.Error("the television that was watched lost its line")
			}
			close(tv.goOn)
			<-done
		})
	}
}

// Whoever may play two streams and starts a third with the same address gets the place of
// the one that was left, and only of that one. While both are watched none ends.
func TestAThirdTelevisionTakesOnlyWhatWasLeft(t *testing.T) {
	o, media := strictMedia(t)
	for _, protocol := range []core.Protocol{"xtream", "m3u"} {
		for _, known := range []int{0, 3} {
			for _, left := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/known=%d/left=%t", protocol, known, left), func(t *testing.T) {
					t.Parallel()
					o := o
					o.StreamLimit = func(*core.User) int { return 2 }
					p := newStrictProvider(t, media, 3, http.StatusForbidden, 0)
					s := strictService(t, o, p, known, false)
					var stops []func()
					for n := range 2 {
						info, err := s.Tune(t.Context(), &core.User{ID: 1}, strictChannel(t, s, fmt.Sprint("C", n)), iptvCaps(protocol, fmt.Sprint(n)))
						if err != nil {
							t.Fatal(err)
						}
						stops = append(stops, playsList(t.Context(), s, info.ID, 1))
					}
					defer stops[0]()
					defer stops[1]()
					if left {
						stops[1]()
					}
					began := time.Now()
					_, err := s.Tune(t.Context(), &core.User{ID: 1}, strictChannel(t, s, "C2"), iptvCaps(protocol, "2"))
					t.Log("after", time.Since(began).Round(100*time.Millisecond), err)
					if left != (err == nil) || !left && !errors.As(err, new(*core.ViewerStreamLimitError)) {
						t.Error(err)
					}
					sleepCtx(t.Context(), time.Second)
					if _, ended := p.count("/0.ts"); ended != 0 {
						t.Error("the television that was watched lost its line")
					}
					if _, ended := p.count("/1.ts"); (ended != 0) != left {
						t.Errorf("the other one ended: %t, left: %t", ended != 0, left)
					}
				})
			}
		}
	}
}

// Right after Ether's own start the provider may still count the streams from before. That
// takes nothing from the wait for the channel the viewer has just left.
func TestAnIPTVAppChangesChannelRightAfterARestart(t *testing.T) {
	o, media := strictMedia(t)
	for _, convert := range []bool{false, true} {
		for _, known := range []int{0, 1} {
			for _, lag := range []time.Duration{0, 2 * time.Second, 5 * time.Second} {
				t.Run(fmt.Sprintf("convert=%t/known=%d/lag=%s", convert, known, lag), func(t *testing.T) {
					t.Parallel()
					p := newStrictProvider(t, media, 1, http.StatusForbidden, lag)
					s := strictService(t, o, p, known, convert)
					old, err := s.Tune(t.Context(), &core.User{ID: 1}, strictChannel(t, s, "C0"), iptvCaps("m3u", "0"))
					if err != nil {
						t.Fatal(err)
					}
					playsList(t.Context(), s, old.ID, 1)()
					s.inputRelay.taps.noteBoot(time.Now())
					began := time.Now()
					_, err = s.Tune(t.Context(), &core.User{ID: 1}, strictChannel(t, s, "C1"), iptvCaps("m3u", "1"))
					asked, _ := p.count("/1.ts")
					t.Log("after", time.Since(began).Round(100*time.Millisecond), "asked", asked)
					if known == 0 && lag == 5*time.Second {
						// A known fault: three of the channel's five openings go to streams from
						// before the restart, and the one that would get the line is the sixth.
						if err == nil || asked != 5 {
							t.Errorf("asked %d times: %v. If it plays now, the known fault is gone", asked, err)
						}
						return
					}
					if err != nil {
						t.Error(err)
					}
				})
			}
		}
	}
}
