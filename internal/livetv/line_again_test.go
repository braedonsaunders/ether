package livetv

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/mediaproc"
)

// strictProvider gives a login its lines and not one more, and counts a line until lag
// after its stream has ended.
type strictProvider struct {
	*httptest.Server
	lines, status int
	lag           time.Duration

	mu    sync.Mutex
	taken int
	asked map[string]int
	ended map[string]int
	total int
	no    int

	act  func(path string, n int) string // what the nth stream of a path does now: "mute", "cut"
	gone map[string]bool                 // paths that are refused whatever is free
	seen func(path string)               // told of each ask, under mu
}

func newStrictProvider(t *testing.T, media []byte, lines, status int, lag time.Duration) *strictProvider {
	p := &strictProvider{lines: lines, status: status, lag: lag, asked: map[string]int{}, ended: map[string]int{}}
	const rate = 800_000 / 8
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/list.m3u" {
			fmt.Fprint(w, p.list())
			return
		}
		p.mu.Lock()
		p.asked[r.URL.Path]++
		p.total++
		nth, act := p.asked[r.URL.Path], p.act
		if p.seen != nil {
			p.seen(r.URL.Path)
		}
		if p.gone[r.URL.Path] {
			p.mu.Unlock()
			w.WriteHeader(p.status)
			return
		}
		if p.taken >= p.lines {
			p.no++
			p.mu.Unlock()
			w.WriteHeader(p.status)
			if p.status == http.StatusOK {
				fmt.Fprint(w, "Too many streams are open for this account")
			}
			return
		}
		p.taken++
		p.mu.Unlock()
		defer func() {
			free := func() { p.mu.Lock(); p.taken--; p.mu.Unlock() }
			p.mu.Lock()
			p.ended[r.URL.Path]++
			p.mu.Unlock()
			if p.lag > 0 {
				time.AfterFunc(p.lag, free)
			} else {
				free()
			}
		}()
		w.Header().Set("Content-Type", "video/mp2t")
		for began, n := time.Now(), 0; ; time.Sleep(50 * time.Millisecond) {
			doing := ""
			if act != nil {
				doing = act(r.URL.Path, nth)
			}
			if doing == "cut" {
				return
			}
			due := min(len(media), int((time.Since(began).Seconds()+6)*rate)/188*188)
			if due > n && doing == "" {
				if _, err := w.Write(media[n:due]); err != nil {
					return
				}
				w.(http.Flusher).Flush()
				n = due
			}
			if r.Context().Err() != nil {
				return // noticed at the next look, as a provider does
			}
		}
	}))
	t.Cleanup(p.Close)
	return p
}

func (p *strictProvider) list() string {
	list := "#EXTM3U\n"
	for n := range 9 {
		list += fmt.Sprintf("#EXTINF:-1 tvg-id=\"c%d\",C%d\n%s/%d.ts\n", n, n, p.URL, n)
	}
	return list
}

func strictMedia(t *testing.T) (Options, []byte) {
	t.Helper()
	m, ffmpeg := steadyBridgeTestManager(t)
	input := filepath.Join(t.TempDir(), "input.ts")
	if out, err := mediaproc.CommandContext(t.Context(), time.Minute, ffmpeg, "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=128x72:rate=25", "-f", "lavfi", "-i", "sine=sample_rate=48000",
		"-t", "240", "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-g", "25", "-b:v", "400k", "-c:a", "aac", "-muxrate", "800k", "-f", "mpegts", input).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v %s", err, out)
	}
	media, err := os.ReadFile(input)
	if err != nil {
		t.Fatal(err)
	}
	return Options{Transcoder: m, Stability: func() string { return stabilityBalanced }}, media
}

func strictService(t *testing.T, o Options, p *strictProvider, known int, convert bool) *Service {
	t.Helper()
	o.HTTPClient = p.Client()
	s := testService(t, o)
	if _, err := s.ImportSource(t.Context(), Source{ID: "p", Name: "P", MaxConnections: known, Playlist: p.list()}); err != nil {
		t.Fatal(err)
	}
	channels, err := s.Channels(t.Context())
	if err != nil || len(channels) != 9 {
		t.Fatal(err, len(channels))
	}
	if convert {
		for _, c := range channels {
			c.Transcode = true
			if _, err := s.SaveChannel(t.Context(), c); err != nil {
				t.Fatal(err)
			}
		}
	}
	return s
}

func strictChannel(t *testing.T, s *Service, name string) string {
	t.Helper()
	channels, err := s.Channels(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range channels {
		if c.Name == name {
			return c.ID
		}
	}
	t.Fatal("no channel", name)
	return ""
}

var strictCaps = core.ClientCaps{ClientID: "tv", Protocol: "plex", Product: "Plex Web", Platform: "Chrome", VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}, HLSContainers: []string{"mpegts", "mp4"}, MaxHeight: 1080, MaxBitrateKbps: 8000}

// Whoever changes the channel gets the line of their own old one, whatever Ether knows of
// the provider's limit, however long the provider goes on counting it, and whether or not
// the app has left the old channel. Whoever else watches keeps theirs.
func TestAChangeOfChannelGetsItsOwnLine(t *testing.T) {
	o, media := strictMedia(t)
	for _, convert := range []bool{false, true} {
		for _, tc := range []struct {
			lines, known int
			lag          time.Duration
			leaves       bool
			status       int
			changes      int
		}{
			{1, 1, 0, false, 403, 4}, {1, 1, 5 * time.Second, false, 503, 2}, {1, 0, 5 * time.Second, true, 403, 2},
			{2, 2, 0, false, 503, 20}, {2, 2, 2 * time.Second, true, 403, 4}, {2, 2, 5 * time.Second, false, 503, 2},
			{2, 0, 0, false, 503, 4}, {2, 0, 0, true, 503, 4}, {2, 0, 2 * time.Second, false, 509, 4},
		} {
			t.Run(fmt.Sprintf("convert=%t/%dof%d/known=%d/lag=%s/leaves=%t/%d", convert, tc.lines, tc.lines, tc.known, tc.lag, tc.leaves, tc.status), func(t *testing.T) {
				p := newStrictProvider(t, media, tc.lines, tc.status, tc.lag)
				s := strictService(t, o, p, tc.known, convert)
				watch := func(user int64, caps core.ClientCaps, name string) (SessionInfo, time.Duration, error) {
					began := time.Now()
					info, err := s.Tune(t.Context(), &core.User{ID: user}, strictChannel(t, s, name), caps)
					return info, time.Since(began), err
				}
				if tc.lines == 2 {
					info, _, err := watch(2, core.ClientCaps{ClientID: "bedroom", HLSContainers: []string{"mpegts"}}, "C8")
					if err != nil {
						t.Fatal("the other viewer:", err)
					}
					watching, stop := context.WithCancel(t.Context())
					defer stop()
					out := newContinuousNotifyWriter()
					go s.ServeContinuous(out, httptest.NewRequest(http.MethodGet, "/stream.ts", nil).WithContext(watching), info.ID, &core.User{ID: 2})
					<-out.written
				}
				old, _, err := watch(1, strictCaps, "C0")
				if err != nil {
					t.Fatal(err)
				}
				for n := range tc.changes {
					if tc.leaves {
						if err := s.Stop(t.Context(), old.ID, &core.User{ID: 1}); err != nil {
							t.Fatal(err)
						}
					}
					p.mu.Lock()
					no, total := p.no, p.total
					p.mu.Unlock()
					next, took, err := watch(1, strictCaps, fmt.Sprintf("C%d", (n+1)%8))
					p.mu.Lock()
					no, total = p.no-no, p.total-total
					p.mu.Unlock()
					if err != nil {
						t.Errorf("change %d after %s, asked %d times: %v", n+1, took.Round(time.Millisecond), total, err)
						continue
					}
					if total > 1+len(askAfterClose) {
						t.Errorf("change %d: the provider was asked %d times", n+1, total)
					}
					t.Logf("change %d: %s, asked %d times, refused %d", n+1, took.Round(10*time.Millisecond), total, no)
					old = next
				}
				p.mu.Lock()
				defer p.mu.Unlock()
				if p.ended["/8.ts"] != 0 {
					t.Error("whoever else watched lost their line")
				}
			})
		}
	}
}

// A provider that refuses whatever Ether does is asked once, and at three times after a
// line has closed. Where nothing closed it gets no such turns. Five people who press at
// once, on one channel or on five, ask no more than that each.
func TestAProviderThatStaysFullIsAskedAFewTimes(t *testing.T) {
	o, media := strictMedia(t)
	for _, tc := range []struct {
		name     string
		known    int
		closes   bool
		people   int
		channels int
		most     int
		status   int
	}{
		{"a line closed", 1, true, 1, 1, 3, 503}, {"a line closed, number unknown", 0, true, 1, 1, 4, 503},
		// No turn of this rule: three more are the repeats after a dropped input (retryDropped).
		{"nothing closed", 3, false, 1, 1, 4, 503}, {"nothing closed, refused", 3, false, 1, 1, 1, 403},
		{"five on one channel", 9, true, 5, 1, 5, 503}, {"five on five", 9, true, 5, 5, 20, 503},
		// One of them asks at each turn, and "too many streams" goes for all. A ninth is
		// known: one that was held up asks for a turn that is over.
		{"five on five, full in so many words", 9, true, 5, 5, 9, 458},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newStrictProvider(t, media, 1, tc.status, time.Hour)
			s := strictService(t, o, p, tc.known, false)
			if tc.closes {
				info, err := s.Tune(t.Context(), &core.User{ID: 1}, strictChannel(t, s, "C0"), strictCaps)
				if err != nil {
					t.Fatal(err)
				}
				if err := s.Stop(t.Context(), info.ID, &core.User{ID: 1}); err != nil {
					t.Fatal(err)
				}
			} else {
				p.mu.Lock()
				p.taken = p.lines
				p.mu.Unlock()
			}
			// A press that sees a rest out asks once more, which is a new and allowed ask. So the
			// asks are counted rest by rest, by what the door has let through, not by a clock.
			channels, rested := map[string]string{}, map[string]int{}
			for n := range tc.channels {
				channels[fmt.Sprintf("/%d.ts", 1+n)] = strictChannel(t, s, fmt.Sprintf("C%d", 1+n))
			}
			p.mu.Lock()
			clear(p.asked)
			p.seen = func(path string) {
				if openingsOf(s, channels[path]) > openingBurst {
					rested[path]++
				}
			}
			p.mu.Unlock()
			if tc.status == 458 {
				// All ten turns of the row above fall together only where they count from
				// one end, so this one closes the line once everybody has been refused.
				s.inputRelay.taps.mu.Lock()
				for _, pace := range s.inputRelay.taps.pace {
					pace.closedAt = time.Now().Add(3 * time.Second)
				}
				s.inputRelay.taps.mu.Unlock()
			}
			var all sync.WaitGroup
			for n := range tc.people {
				all.Go(func() {
					caps := strictCaps
					caps.ClientID = fmt.Sprint("tv", n)
					if _, err := s.Tune(t.Context(), &core.User{ID: int64(n + 1)}, strictChannel(t, s, fmt.Sprintf("C%d", 1+n%tc.channels)), caps); err == nil {
						t.Error("a picture without a line")
					}
				})
			}
			all.Wait()
			p.mu.Lock()
			defer p.mu.Unlock()
			sum := 0
			for path, n := range p.asked {
				if rested[path] > 1 {
					t.Errorf("%s was asked %d times after one rest", path, rested[path])
				}
				n -= rested[path]
				if sum += n; n > 1+len(askAfterClose) && n > tc.most {
					t.Errorf("%s was asked %d times", path, n)
				}
			}
			if sum > tc.most {
				t.Errorf("asked %d times, at most %d", sum, tc.most)
			}
			t.Logf("asked %d times", sum)
		})
	}
}

// The film list is read in the background with a line that is only lent to it. A viewer gets
// that line at once, and the list goes on later behind what it had complete.
func TestTheFilmListMakesWayForAViewer(t *testing.T) {
	o, media := strictMedia(t)
	p := newStrictProvider(t, media, 1, http.StatusForbidden, 0)
	live := p.Config.Handler
	var mu sync.Mutex
	hang, asked, hanging := true, map[string]int{}, make(chan struct{}, 9)
	p.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "player_api.php") {
			live.ServeHTTP(w, r)
			return
		}
		action := r.URL.Query().Get("action")
		mu.Lock()
		asked[action]++
		wait := hang && action == "get_series"
		mu.Unlock()
		if action == "" {
			fmt.Fprint(w, `{"user_info":{"auth":1,"status":"Active","max_connections":"1"}}`)
			return
		}
		p.mu.Lock()
		p.taken++
		p.mu.Unlock()
		defer func() { p.mu.Lock(); p.taken--; p.mu.Unlock() }()
		switch action {
		case "get_vod_streams":
			fmt.Fprint(w, `[{"stream_id":1,"name":"Film (2020)"},{"stream_id":2,"name":"Another (2021)"}]`)
		case "get_series":
			fmt.Fprint(w, `[{"series_id":"3","name":"A Show (2019)"}`)
			if w.(http.Flusher).Flush(); wait {
				hanging <- struct{}{}
				<-r.Context().Done()
				return
			}
			fmt.Fprint(w, `]`)
		default:
			fmt.Fprint(w, `[]`)
		}
	})
	o.HTTPClient = p.Client()
	s := testService(t, o)
	off := false
	if _, err := s.ImportSource(t.Context(), Source{ID: "p", Name: "P", VOD: true, LiveTV: &off, MaxConnections: 1, Auth: &SourceAuth{Type: "xtream", Server: p.URL, Username: "u", Password: "p"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveChannel(t.Context(), Channel{ID: "c", Name: "C", Number: "1", Kind: "iptv", Enabled: true, SourceID: "p", StreamURL: p.URL + "/live/u/p/1.ts"}); err != nil {
		t.Fatal(err)
	}
	read := make(chan error, 1)
	go func() { read <- s.RefreshVOD(t.Context(), "p") }()
	<-hanging
	info, err := s.Tune(t.Context(), &core.User{ID: 1}, "c", strictCaps)
	if err != nil {
		t.Fatal("the viewer:", err)
	}
	if err := <-read; !errors.Is(err, ErrProviderBusy) {
		t.Fatalf("the list that made way: %v", err)
	}
	if err := s.RefreshVOD(t.Context(), "p"); !errors.Is(err, ErrProviderBusy) {
		t.Fatalf("the list beside a viewer: %v", err)
	}
	if err := s.Stop(t.Context(), info.ID, &core.User{ID: 1}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	hang = false
	mu.Unlock()
	if err := s.RefreshVOD(t.Context(), "p"); err != nil {
		t.Fatal(err)
	}
	var status Source
	status.ID, status.VOD = "p", true
	s.fillVODStatus(t.Context(), &status)
	if v := status.VODStatus; v.Movies != 2 || v.Series != 1 || v.Error != "" {
		t.Errorf("the lists: %+v", *v)
	}
	mu.Lock()
	defer mu.Unlock()
	if asked["get_vod_streams"] != 1 || asked["get_series"] != 2 {
		t.Errorf("the complete list was read again: %v", asked)
	}
	if len(s.vodStages) != 0 {
		t.Error("the finished lists were kept")
	}
}

// The helper that fetches the next pieces of a playlist channel stands behind a viewer who
// waits for a line.
func TestAPieceFetchedAheadWaitsBehindAViewer(t *testing.T) {
	s := &Service{}
	ctx := context.WithValue(t.Context(), exportSourcesKey{}, map[string]authEntry{"home": {limit: 2}})
	first, err := s.acquireProviderInput(ctx, "home", "first", 2)
	if err != nil {
		t.Fatal(err)
	}
	defer first()
	defer s.inputRelay.taps.preferViewer("home")()
	h := hlsInput{g: &inputGrant{ctx: ctx, source: "home", service: s, steady: true, reserve: 1}}
	if extra := h.extraSlot(s); extra != nil {
		defer extra()
	}
	second, err := s.acquireProviderInput(ctx, "home", "second", 2)
	if err != nil {
		t.Fatalf("segment helper took the line before the waiting viewer: %v", err)
	}
	second()
}

// watchContinuously reads a session the way an IPTV app does.
func watchContinuously(t *testing.T, s *Service, id string, user int64) *continuousNotifyWriter {
	watching, stop := context.WithCancel(t.Context())
	t.Cleanup(stop)
	out := newContinuousNotifyWriter()
	go s.ServeContinuous(out, httptest.NewRequest(http.MethodGet, "/stream.ts", nil).WithContext(watching), id, &core.User{ID: user})
	<-out.written
	return out
}

func (w *continuousNotifyWriter) size() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Len()
}

func (p *strictProvider) count(path string) (asked, ended int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.asked[path], p.ended[path]
}

func until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for !ok() {
		if !sleepCtx(t.Context(), 20*time.Millisecond) {
			t.Error("never:", what)
			return
		}
	}
}

// Several inputs of one channel on the same account wait for the same line, and one of them
// asks at each turn, up to the last.
func TestTheInputsOfOneAccountShareTheTurns(t *testing.T) {
	o, media := strictMedia(t)
	for _, convert := range []bool{false, true} {
		for _, inputs := range []int{2, 3} {
			t.Run(fmt.Sprintf("convert=%t/%d", convert, inputs), func(t *testing.T) {
				p := newStrictProvider(t, media, 1, http.StatusForbidden, 5*time.Second)
				s := strictService(t, o, p, 1, convert)
				c, err := s.Channel(t.Context(), strictChannel(t, s, "C1"))
				if err != nil {
					t.Fatal(err)
				}
				for n := 1; n < inputs; n++ {
					c.StreamSources = append(c.StreamSources, StreamSource{ID: fmt.Sprint("more", n), Name: "More", URL: fmt.Sprintf("%s/more%d.ts", p.URL, n), AuthSourceID: "p", Enabled: true})
				}
				if _, err := s.SaveChannel(t.Context(), c); err != nil {
					t.Fatal(err)
				}
				if _, err := s.Tune(t.Context(), &core.User{ID: 1}, strictChannel(t, s, "C0"), strictCaps); err != nil {
					t.Fatal(err)
				}
				p.mu.Lock()
				before := p.total
				p.mu.Unlock()
				if _, err := s.Tune(t.Context(), &core.User{ID: 1}, c.ID, strictCaps); err != nil {
					t.Error(err)
				}
				p.mu.Lock()
				defer p.mu.Unlock()
				// Each is asked once by itself; the turns after that are for all of them.
				if n := p.total - before; n > inputs+len(askAfterClose) {
					t.Errorf("asked %d times", n)
				}
			})
		}
	}
}

// A refusal is about the input it was given for: the next one of the same account is asked
// next, without a wait and however few turns are left. Only an answer that means a full
// account goes for them all.
func TestARefusedInputLeavesTheNextOneItsChance(t *testing.T) {
	t.Run("full, then only refused", func(t *testing.T) {
		// Inputs that are tried side by side: the later answer takes nothing back.
		s := testService(t, Options{})
		s.inputRelay.taps.fromBefore = map[string]time.Time{"p": time.Now().Add(time.Hour)}
		asks, c := &lineAsks{}, Channel{ID: "c", SourceID: "p"}
		for i, tc := range []struct {
			status int
			waits  bool
		}{{http.StatusForbidden, false}, {458, true}, {http.StatusForbidden, true}} {
			if again, _ := s.askLineAgain(t.Context(), asks, c, StreamSource{ID: fmt.Sprint(i)}, providerResponseError(tc.status)); !again {
				t.Fatal(i, "no turn")
			}
			if _, waits := asks.turn("p", "next"); waits != tc.waits {
				t.Errorf("after answer %d the next input waits: %t", i+1, waits)
			}
		}
	})
	o, media := strictMedia(t)
	for _, convert := range []bool{false, true} {
		for _, known := range []int{0, 1} {
			for _, status := range []int{http.StatusForbidden, 509} {
				t.Run(fmt.Sprintf("convert=%t/known=%d/%d", convert, known, status), func(t *testing.T) {
					p := newStrictProvider(t, media, 1, status, 0)
					p.gone = map[string]bool{"/1.ts": true, "/dead.ts": true}
					s := strictService(t, o, p, known, convert)
					c, err := s.Channel(t.Context(), strictChannel(t, s, "C1"))
					if err != nil {
						t.Fatal(err)
					}
					for _, name := range []string{"dead", "2"} {
						c.StreamSources = append(c.StreamSources, StreamSource{ID: name, Name: name, URL: p.URL + "/" + name + ".ts", AuthSourceID: "p", Enabled: true})
					}
					if _, err := s.SaveChannel(t.Context(), c); err != nil {
						t.Fatal(err)
					}
					// A stream of the account ended a while ago: one turn is left at most.
					taps := &s.inputRelay.taps
					taps.mu.Lock()
					taps.fromBefore = map[string]time.Time{"p": time.Now().Add(-4 * time.Second)}
					taps.mu.Unlock()
					_, err = s.Tune(t.Context(), &core.User{ID: 1}, c.ID, strictCaps)
					first, _ := p.count("/1.ts")
					dead, _ := p.count("/dead.ts")
					next, _ := p.count("/2.ts")
					t.Logf("asked %d, %d and %d times: %v", first, dead, next, err)
					if status == http.StatusForbidden && (err != nil || next != 1) {
						t.Error("the input that works was not asked")
					}
					// Once each, and once more at each turn. (Where the repeat ends in another
					// answer, a 404 say, the next one may use that turn, too: once more each.)
					if first+dead > 2+len(askAfterClose) {
						t.Error("the others were asked again and again")
					}
				})
			}
		}
	}
}

// A provider counts the streams from before a restart of Ether for a while.
func TestAStartAfterARestartWaitsForTheOldLines(t *testing.T) {
	o, media := strictMedia(t)
	for _, tc := range []struct {
		name  string
		ago   time.Duration
		opens bool
	}{{"just started", 0, true}, {"long running", time.Hour, false}} {
		t.Run(tc.name, func(t *testing.T) {
			p := newStrictProvider(t, media, 1, http.StatusForbidden, 0)
			s := strictService(t, o, p, 1, false)
			s.inputRelay.taps.noteBoot(time.Now().Add(-tc.ago))
			p.mu.Lock()
			p.taken = 1
			p.mu.Unlock()
			time.AfterFunc(2*time.Second, func() { p.mu.Lock(); p.taken--; p.mu.Unlock() })
			_, err := s.Tune(t.Context(), &core.User{ID: 1}, strictChannel(t, s, "C0"), strictCaps)
			asked, _ := p.count("/0.ts")
			if (err == nil) != tc.opens || !tc.opens && asked != 1 {
				t.Errorf("asked %d times: %v", asked, err)
			}
		})
	}
}

// openingsOf is how many openings the door has let through for a channel's input.
func openingsOf(s *Service, channel string) (n int) {
	d := &s.inputRelay.door
	d.mu.Lock()
	defer d.mu.Unlock()
	for key, o := range d.inputs {
		if strings.HasPrefix(key, channel+"\x00") {
			n = max(n, o.failed)
		}
	}
	return n
}

// While a line is known to be free, a channel that cannot open costs nobody the old one.
func TestAChannelThatIsGoneLeavesTheOldPicture(t *testing.T) {
	o, media := strictMedia(t)
	p := newStrictProvider(t, media, 2, http.StatusForbidden, 0)
	p.gone = map[string]bool{"/1.ts": true}
	s := strictService(t, o, p, 2, false)
	old, err := s.Tune(t.Context(), &core.User{ID: 1}, strictChannel(t, s, "C0"), strictCaps)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Tune(t.Context(), &core.User{ID: 1}, strictChannel(t, s, "C1"), strictCaps); err == nil {
		t.Fatal("a picture of a channel that is gone")
	}
	s.mu.Lock()
	kept := s.sessions[old.ID] != nil
	s.mu.Unlock()
	if _, ended := p.count("/0.ts"); !kept || ended != 0 {
		t.Errorf("kept %t, ended %d", kept, ended)
	}
}

// Who watches alone on two lines gets the second one when the stream goes silent, before
// the first is given up. Somebody who presses meanwhile gets it from them.
func TestASilentStreamIsReplacedOnTheLastLine(t *testing.T) {
	o, media := strictMedia(t)
	for _, second := range []bool{false, true} {
		t.Run(fmt.Sprintf("second person=%t", second), func(t *testing.T) {
			p := newStrictProvider(t, media, 2, http.StatusForbidden, 0)
			var mute atomic.Bool
			p.act = func(path string, n int) string {
				if path == "/0.ts" && mute.Load() && (n == 1 || second) {
					return "mute"
				}
				return ""
			}
			s := strictService(t, o, p, 2, false)
			info, err := s.Tune(t.Context(), &core.User{ID: 1}, strictChannel(t, s, "C0"), core.ClientCaps{ClientID: "bedroom", HLSContainers: []string{"mpegts"}})
			if err != nil {
				t.Fatal(err)
			}
			out := watchContinuously(t, s, info.ID, 1)
			mute.Store(true)
			until(t, "a replacement", func() bool { asked, _ := p.count("/0.ts"); return asked > 1 })
			if second {
				// The replacement sends nothing either. The first stays until one does.
				sleepCtx(t.Context(), 500*time.Millisecond)
				if _, ended := p.count("/0.ts"); ended != 0 {
					t.Error("the silent stream was given up before its replacement was there")
				}
				if _, err := s.Tune(t.Context(), &core.User{ID: 2}, strictChannel(t, s, "C1"), strictCaps); err != nil {
					t.Error("the second person:", err)
				}
				return
			}
			had := out.size()
			until(t, "the picture again", func() bool { return out.size() > had+len(media)/60 })
		})
	}
}

// A channel somebody came to by a change comes back after the provider has cut it, though
// the provider goes on counting the old stream for seconds.
func TestARunningChannelComesBackAfterACut(t *testing.T) {
	o, media := strictMedia(t)
	p := newStrictProvider(t, media, 1, 509, 5*time.Second)
	var cut atomic.Bool
	p.act = func(path string, n int) string {
		if path == "/1.ts" && cut.Load() && cut.Swap(false) {
			return "cut"
		}
		return ""
	}
	s := strictService(t, o, p, 1, false)
	caps := core.ClientCaps{ClientID: "bedroom", HLSContainers: []string{"mpegts"}}
	if _, err := s.Tune(t.Context(), &core.User{ID: 1}, strictChannel(t, s, "C0"), caps); err != nil {
		t.Fatal(err)
	}
	info, err := s.Tune(t.Context(), &core.User{ID: 1}, strictChannel(t, s, "C1"), caps)
	if err != nil {
		t.Fatal(err)
	}
	out := watchContinuously(t, s, info.ID, 1)
	before, _ := p.count("/1.ts")
	cut.Store(true)
	until(t, "the cut", func() bool { _, ended := p.count("/1.ts"); return ended == 1 })
	had := out.size()
	until(t, "the picture again", func() bool { return out.size() > had+len(media)/10 })
	asked, _ := p.count("/1.ts")
	t.Logf("asked %d times after the cut", asked-before)
}

// The marks of a start end with its first opening. One 503 and one 509 on the playlist or
// on a piece of the running channel are asked over as they always were.
func TestAStartEndsWithItsFirstOpening(t *testing.T) {
	var answers sync.Map
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if code, ok := answers.LoadAndDelete(r.URL.Path); ok {
			w.WriteHeader(code.(int))
			return
		}
		fmt.Fprint(w, "#EXTM3U\n")
	}))
	defer up.Close()
	s := testService(t, Options{HTTPClient: up.Client()})
	if _, err := s.ImportSource(t.Context(), Source{ID: "p", Name: "P", Playlist: "#EXTM3U\n#EXTINF:-1,C\n" + up.URL + "/list.m3u8\n"}); err != nil {
		t.Fatal(err)
	}
	ss := &session{ctx: t.Context(), info: SessionInfo{ID: "s", Channel: Channel{ID: "c", SourceID: "p"}}}
	if err := s.grantInput(ss, StreamSource{ID: "in", AuthSourceID: "p", URL: up.URL + "/list.m3u8", Enabled: true}, http.Header{}); err != nil {
		t.Fatal(err)
	}
	defer s.revokeInput(ss)
	s.markStart(t.Context(), ss, true)
	g := s.healthGrant(ss)
	fetch := func(path string, segment bool) {
		t.Helper()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		get := s.relayFetch
		if segment {
			get = func(ctx context.Context, cancel context.CancelFunc, g *inputGrant, raw string, in *http.Request) (*http.Response, error) {
				return s.relayFetchAs(ctx, cancel, g, raw, in, true)
			}
		}
		res, err := get(ctx, cancel, g, up.URL+path, &http.Request{Header: http.Header{}})
		if err != nil {
			t.Fatal(path, err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatal(path, res.StatusCode)
		}
	}
	fetch("/list.m3u8", false)
	for _, code := range []int{503, 509} {
		answers.Store("/list.m3u8", code)
		fetch("/list.m3u8", false)
		answers.Store("/1.ts", code)
		fetch("/1.ts", true)
	}
}

// A film list that keeps making way tries less and less often.
func TestTheFilmListRestsLongerEachTime(t *testing.T) {
	reads := 0
	var s *Service
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("action") {
		case "":
			fmt.Fprint(w, `{"user_info":{"auth":1,"status":"Active","max_connections":"1"}}`)
		case "get_vod_streams":
			reads++
			fmt.Fprint(w, `[{"stream_id":1,"name":"Film (2020)"}`)
			w.(http.Flusher).Flush()
			go s.inputRelay.taps.endSpares(t.Context(), "p") // somebody presses
			<-r.Context().Done()
		default:
			fmt.Fprint(w, `[]`)
		}
	}))
	defer up.Close()
	now := time.Date(2026, 12, 28, 18, 0, 0, 0, time.UTC)
	s = testService(t, Options{HTTPClient: up.Client(), Now: func() time.Time { return now }})
	off := false
	if _, err := s.ImportSource(t.Context(), Source{ID: "p", Name: "P", VOD: true, LiveTV: &off, MaxConnections: 1, Auth: &SourceAuth{Type: "xtream", Server: up.URL, Username: "u", Password: "p"}}); err != nil {
		t.Fatal(err)
	}
	sources, err := s.xtreamVODSources(t.Context())
	if err != nil || len(sources) != 1 {
		t.Fatal(err, len(sources))
	}
	rests := map[string]vodRest{}
	for end := now.Add(4 * time.Hour); now.Before(end); {
		now = now.Add(s.refreshDueVOD(sources, rests))
	}
	if reads < 4 || reads > 12 {
		t.Errorf("read %d times in four hours", reads)
	}
	t.Logf("read %d times in four hours", reads)
}

type bodyWithEnd struct {
	io.Reader
	end func()
}

func (b *bodyWithEnd) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err != nil {
		b.end()
	}
	return n, err
}

func (*bodyWithEnd) Close() error { return nil }

// A piece that was complete when the helper lost its line is used, not fetched and counted
// a second time.
func TestAPieceThatIsCompleteIsNotFetchedAgain(t *testing.T) {
	var h *hlsInput
	asked := 0
	client := &http.Client{Transport: lifecycleTransport(func(r *http.Request) (*http.Response, error) {
		asked++
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Request: r, Body: &bodyWithEnd{strings.NewReader("piece"), func() {
			h.mu.Lock()
			stop := h.stopHelp
			h.mu.Unlock()
			stop()
		}}}, nil
	})}
	s := testService(t, Options{HTTPClient: client})
	ss := &session{ctx: t.Context(), info: SessionInfo{ID: "s", Channel: Channel{ID: "c"}}}
	if err := s.grantInput(ss, StreamSource{ID: "in", URL: "http://93.184.216.34/list.m3u8", Enabled: true}, http.Header{}); err != nil {
		t.Fatal(err)
	}
	defer s.revokeInput(ss)
	g := s.healthGrant(ss)
	f := &hlsFetch{url: "http://93.184.216.34/1.ts", done: make(chan struct{})}
	h = &hlsInput{g: g, queue: []*hlsFetch{f}}
	h.help()
	select {
	case <-f.done:
	default:
		t.Error("the piece was put back")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if asked != 1 || h.held != len("piece") {
		t.Errorf("asked %d times, holds %d", asked, h.held)
	}
}

// A converted start opens its channel once, also when it turns out only after a look that
// this app needs it converted, or that it plays without that.
func TestAConvertedStartOpensItsChannelOnce(t *testing.T) {
	m, ffmpeg := steadyBridgeTestManager(t)
	video := []string{"-f", "lavfi", "-i", "testsrc2=size=128x72:rate=25"}
	audio := []string{"-f", "lavfi", "-i", "sine=sample_rate=48000"}
	x264 := []string{"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-g", "25", "-b:v", "400k"}
	vela := core.ClientCaps{ClientID: "tv", Protocol: "vela", Product: "Vela", Platform: "web", VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}, HLSContainers: []string{"fmp4"}, MaxHeight: 1080, MaxBitrateKbps: 8000}
	for _, tc := range []struct {
		name    string
		args    []string
		caps    core.ClientCaps
		convert bool
	}{
		{"a codec the app lacks", slices.Concat(video, audio, []string{"-c:v", "mpeg2video", "-g", "12", "-b:v", "500k", "-c:a", "mp2"}), vela, false},
		{"a codec the app lacks, always converted", slices.Concat(video, audio, []string{"-c:v", "mpeg2video", "-g", "12", "-b:v", "500k", "-c:a", "mp2"}), vela, true},
		{"radio", slices.Concat(audio, []string{"-c:a", "aac"}), strictCaps, true},
		{"no sound", slices.Concat(video, x264), strictCaps, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := filepath.Join(t.TempDir(), "input.ts")
			args := slices.Concat([]string{"-v", "error"}, tc.args, []string{"-t", "120", "-muxrate", "800k", "-f", "mpegts", input})
			if out, err := mediaproc.CommandContext(t.Context(), time.Minute, ffmpeg, args...).CombinedOutput(); err != nil {
				t.Fatalf("fixture: %v %s", err, out)
			}
			media, err := os.ReadFile(input)
			if err != nil {
				t.Fatal(err)
			}
			p := newStrictProvider(t, media, 1, http.StatusForbidden, 5*time.Second)
			var log bytes.Buffer // read once the service has ended
			s := strictService(t, Options{Transcoder: m, Stability: func() string { return stabilityBalanced }, Logger: slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug}))}, p, 1, tc.convert)
			id := strictChannel(t, s, "C0")
			_, err = s.Tune(t.Context(), &core.User{ID: 1}, id, tc.caps)
			if asked, _ := p.count("/0.ts"); err != nil || asked != 1 {
				t.Errorf("opened %d times: %v; %+v", asked, err, Diagnose("tune", err))
				s.Close()
				t.Logf("the channel's log:\n%s", log.String())
			}
		})
	}
}

// With two sign-ins of one line each, the one whose line is closing is asked again until
// the provider has noticed, also by somebody who presses while it rests for being full.
func TestASignInThatIsClosingIsAskedAgain(t *testing.T) {
	o, media := strictMedia(t)
	for _, convert := range []bool{false, true} {
		for _, hasty := range []bool{false, true} {
			t.Run(fmt.Sprintf("convert=%t/hasty=%t", convert, hasty), func(t *testing.T) {
				first := newStrictProvider(t, media, 1, http.StatusForbidden, 5*time.Second)
				second := newStrictProvider(t, media, 1, http.StatusForbidden, 5*time.Second)
				o.HTTPClient = first.Client()
				s := testService(t, o)
				if _, err := s.ImportSource(t.Context(), Source{ID: "p", Name: "P", PlaylistURL: first.URL + "/list.m3u", Logins: []ProviderLogin{{ID: "two", PlaylistURL: second.URL + "/list.m3u"}}}); err != nil {
					t.Fatal(err)
				}
				if convert {
					channels, err := s.Channels(t.Context())
					if err != nil {
						t.Fatal(err)
					}
					for _, c := range channels {
						c.Transcode = true
						if _, err := s.SaveChannel(t.Context(), c); err != nil {
							t.Fatal(err)
						}
					}
				}
				other, err := s.Tune(t.Context(), &core.User{ID: 2}, strictChannel(t, s, "C8"), core.ClientCaps{ClientID: "bedroom", HLSContainers: []string{"mpegts"}})
				if err != nil {
					t.Fatal(err)
				}
				watchContinuously(t, s, other.ID, 2)
				if _, err := s.Tune(t.Context(), &core.User{ID: 1}, strictChannel(t, s, "C0"), strictCaps); err != nil {
					t.Fatal(err)
				}
				if hasty {
					pressed, stop := context.WithTimeout(t.Context(), time.Second)
					if _, err := s.Tune(pressed, &core.User{ID: 1}, strictChannel(t, s, "C2"), strictCaps); err == nil {
						t.Error("a picture though the line still counts")
					}
					stop()
				}
				// On a busy machine the sign-in rests a moment longer than until the turn.
				changed, done := context.WithCancel(t.Context())
				go func() {
					refused := 0
					for sleepCtx(changed, 10*time.Millisecond) {
						second.mu.Lock()
						no := second.no
						second.mu.Unlock()
						p := &s.loginPool
						p.mu.Lock()
						if until := p.failed["p\x00two"]; no > refused && !until.IsZero() {
							refused, p.failed["p\x00two"] = no, until.Add(200*time.Millisecond)
						}
						p.mu.Unlock()
					}
				}()
				_, err = s.Tune(t.Context(), &core.User{ID: 1}, strictChannel(t, s, "C1"), strictCaps)
				if done(); err != nil {
					t.Error(err)
				}
				asked, _ := first.count("/1.ts")
				more, _ := second.count("/1.ts")
				if asked+more > 1+len(askAfterClose) {
					t.Errorf("asked %d and %d times", asked, more)
				}
				t.Logf("asked %d and %d times", asked, more)
			})
		}
	}
}

// Some apps say that they left the old channel only after they pressed the next one.
func TestAStopThatComesAfterThePress(t *testing.T) {
	o, media := strictMedia(t)
	for _, convert := range []bool{false, true} {
		t.Run(fmt.Sprintf("convert=%t", convert), func(t *testing.T) {
			p := newStrictProvider(t, media, 1, http.StatusForbidden, 0)
			s := strictService(t, o, p, 0, convert)
			before := strictCaps
			before.ClientID = "the same TV as another device"
			old, err := s.Tune(t.Context(), &core.User{ID: 1}, strictChannel(t, s, "C0"), before)
			if err != nil {
				t.Fatal(err)
			}
			p.mu.Lock()
			no := p.no
			p.mu.Unlock()
			go func() {
				until(t, "a refusal", func() bool { p.mu.Lock(); defer p.mu.Unlock(); return p.no > no })
				_ = s.Stop(t.Context(), old.ID, &core.User{ID: 1})
			}()
			if _, err := s.Tune(t.Context(), &core.User{ID: 1}, strictChannel(t, s, "C1"), strictCaps); err != nil {
				t.Error(err)
			}
		})
	}
}

// A viewer who gets no line hears so, and an app is told to come back. Where Ether holds
// no stream of the account it does not claim to know.
func TestAFullLineSaysSo(t *testing.T) {
	o, media := strictMedia(t)
	for _, tc := range []struct {
		name         string
		ours, played bool // Ether holds the line; the channel had a picture before
		status       int
		said, fault  bool
	}{
		{"it played before", true, true, http.StatusForbidden, true, false},
		{"it never played", true, false, http.StatusForbidden, true, true}, // only the words are a guess
		{"the provider says so", true, false, 458, true, false},
		{"nothing of ours is open", false, true, http.StatusForbidden, false, true},
	} {
		for _, convert := range []bool{false, true} {
			ours := tc.ours
			t.Run(fmt.Sprintf("%s/convert=%t", tc.name, convert), func(t *testing.T) {
				p := newStrictProvider(t, media, 1, tc.status, 0)
				s := strictService(t, o, p, 0, convert)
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
				if ours {
					other, err := s.Tune(t.Context(), &core.User{ID: 2}, strictChannel(t, s, "C8"), core.ClientCaps{ClientID: "bedroom", HLSContainers: []string{"mpegts"}})
					if err != nil {
						t.Fatal(err)
					}
					watchContinuously(t, s, other.ID, 2)
				} else {
					p.mu.Lock()
					p.taken = 1
					p.mu.Unlock()
				}
				_, err = s.Tune(t.Context(), &core.User{ID: 1}, c.ID, strictCaps)
				if err == nil {
					t.Fatal("a picture without a line")
				}
				w := httptest.NewRecorder()
				said := frontend.WritePlaybackSourceProblem(w, err, "de")
				word := "belegt"
				if tc.status == http.StatusForbidden {
					word = "abgelehnt" // a bare 403 is told as a refusal, not as a limit
				}
				if said != tc.said || said && (w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" || !strings.Contains(w.Body.String(), word)) {
					t.Errorf("%v: %d %v %s", err, w.Code, w.Header(), w.Body)
				}
				if _, ended := p.count("/8.ts"); ended != 0 {
					t.Error("whoever watched lost their line")
				}
				if counts := s.sourceStatus(c.ID, c.StreamSources[0]).Failures > 0; counts != tc.fault {
					t.Errorf("a fault of the channel: %t", counts)
				}
			})
		}
	}
}

// Ten people wait for the same line. At each turn one of them asks, and "too many streams"
// goes for all. When there is a line, the next one asks at once.
func TestOneAsksForAllWhoWait(t *testing.T) {
	r := &tapRegistry{}
	at := time.Now()
	wait := func(lines int, at time.Time) (played, asked int) {
		var mu sync.Mutex
		var all sync.WaitGroup
		full := errors.New("full")
		for range 10 {
			all.Go(func() {
				ask, err := r.askFor(t.Context(), "account", at)
				if err != nil {
					if !errors.Is(err, full) {
						t.Error(err)
					}
					return
				}
				mu.Lock()
				asked++
				free := played < lines
				if free {
					played++
				}
				mu.Unlock()
				if free {
					ask.end(nil)
				} else {
					ask.end(full)
				}
			})
		}
		all.Wait()
		return played, asked
	}
	for n, lines := range []int{0, 1, 2, 9, 10} {
		played, asked := wait(lines, at.Add(time.Duration(n)*time.Second))
		if want := min(lines+1, 10); played != lines || asked != want {
			t.Errorf("%d lines: %d play, asked %d times, want %d", lines, played, asked, want)
		}
	}
	// One whose request is never answered holds up the next only for a moment.
	silent, err := r.askFor(t.Context(), "account", at.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	silent.asks()
	if _, err := r.askFor(t.Context(), "account", at.Add(time.Hour)); err != nil {
		t.Error("the next one took an answer that never came:", err)
	}
}

// Two presses of one device that overtake each other on their way: the later one plays.
func TestTheLaterPressPlays(t *testing.T) {
	o, media := strictMedia(t)
	p := newStrictProvider(t, media, 1, http.StatusForbidden, 0)
	s := strictService(t, o, p, 1, false)
	now := time.Now()
	later, err := s.Tune(core.WithPressed(t.Context(), now), &core.User{ID: 1}, strictChannel(t, s, "C1"), strictCaps)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Tune(core.WithPressed(t.Context(), now.Add(-time.Second)), &core.User{ID: 1}, strictChannel(t, s, "C0"), strictCaps); err == nil || !s.Running(later.ID) {
		t.Error("the press before it ended it", err)
	}
	if asked, _ := p.count("/0.ts"); asked != 0 {
		t.Error("the provider was asked for a channel nobody wants any more")
	}
	if _, err := s.Tune(core.WithPressed(t.Context(), now.Add(time.Second)), &core.User{ID: 1}, strictChannel(t, s, "C0"), strictCaps); err != nil || s.Running(later.ID) {
		t.Error("the next press", err)
	}
}
