package plex

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/resolver"
)

// silentServer takes every request for the first copy and never answers it.
type silentServer struct {
	silent  atomic.Bool
	givesUp bool // the reader ends its wait by itself, before the play is given up
	debrid  bool // a debrid provider's server, not a Usenet one
	asked   atomic.Int32
	checked atomic.Int32 // checks of the first copy before it is opened
	waiting chan struct{}
}

func (s *silentServer) Check(ctx context.Context, nzb []byte) (bool, error) {
	return s.CheckRelease(ctx, string(nzb), nzb)
}

// CheckRelease asks the server for some articles of the copy.
func (s *silentServer) CheckRelease(ctx context.Context, id string, _ []byte) (bool, error) {
	if id != "first" {
		return true, nil
	}
	s.checked.Add(1)
	if s.silent.Load() {
		<-ctx.Done()
		return false, ctx.Err()
	}
	return true, nil
}

type silentSource struct {
	*issue94Source
	server *silentServer
}

func (s silentSource) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	if !s.server.silent.Load() {
		return s.issue94Source.ReadAt(p, off)
	}
	s.server.asked.Add(1)
	if _, checks := ctx.Deadline(); s.server.givesUp && !checks {
		return 0, fmt.Errorf("reading the article: %w", os.ErrDeadlineExceeded)
	}
	select {
	case s.server.waiting <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return 0, ctx.Err()
}

// silentHost is a debrid provider's server, whose links can be tried again.
type silentHost struct{ silentSource }

func (silentHost) RetryDirectPlay() bool { return true }

type silentEngine struct {
	issue94Engine
	server *silentServer
}

func (e silentEngine) Open(_ context.Context, id string, _ []byte) (core.MediaSource, error) {
	source := &issue94Source{bytes.NewReader(bytes.Repeat([]byte("x"), midfilmBytes)), id}
	if id == "first" {
		if e.server.debrid {
			return silentHost{silentSource{source, e.server}}, nil
		}
		return silentSource{source, e.server}, nil
	}
	return source, nil
}

// The viewer plays the original file in Plex and changes the audio track, which
// binds what follows to the same copy. Then its server goes silent: it takes
// every request and answers none. The film goes on in the other copy at the next
// press of Play, and the first copy is good again once its server answers.
func TestPlexLeavesACopyWhoseServerWentSilent(t *testing.T) {
	for _, c := range []struct {
		name            string
		givesUp, debrid bool
		watched         bool // the watch over the play runs
		checks          bool // copies are checked before they are opened
	}{
		{"playback stops waiting", false, false, true, false},
		{"the reader stops waiting", true, false, true, false},
		{"a debrid server, and playback stops waiting", false, true, true, false},
		{"a debrid server, and the read runs out of time", false, true, false, false},
		{"the check before the start gets no answer either", false, false, true, true},
	} {
		t.Run(c.name, func(t *testing.T) { leavesSilentCopy(t, c.givesUp, c.debrid, c.watched, c.checks) })
	}
}

func leavesSilentCopy(t *testing.T, givesUp, debrid, watched, checked bool) {
	host := &silentServer{givesUp: givesUp, debrid: debrid, waiting: make(chan struct{}, 1)}
	var ahead atomic.Int64
	checks := 50 * time.Millisecond
	if !watched {
		checks = time.Hour
	}
	cfg := config.Defaults(t.TempDir())
	cfg.Quality.Default, cfg.Quality.DefaultAway, cfg.Quality.Rules = "test", "", nil
	cfg.Quality.Profiles = []core.QualityProfile{{Name: "test", MaxHeight: 1080}}
	cfg.Cache.DisableSpeculation = true
	cfg.Cache.DetailWarmup = "off"
	first := mobileSlotRelease("first", "Fjord.Harbor.1999.1080p.WEB-DL.H.264.DDP5.1-AAA", 9)
	second := mobileSlotRelease("second", "Fjord.Harbor.1999.1080p.WEB-DL.H.264.DDP5.1-BBB", 8)
	if debrid {
		first.Protocol, second.Protocol = core.ProtocolTorrent, core.ProtocolTorrent
	}
	var health core.HealthChecker
	if checked {
		health = host
	}
	now := func() time.Time { return time.Now().Add(time.Duration(ahead.Load())) }
	rs := resolver.New(&issue94Indexer{[]core.Release{first, second}}, health, nil, cfg, resolver.Options{Now: now})
	defer rs.Close()
	f := newFixture(func(d *testServerDeps) {
		setDepsConfig(d, func() config.Config { return cfg })
		d.DisableEnrichment = true
	})
	defer f.srv.Close()
	tr := &issue94Transcoder{newFakeTranscoder(core.Decision{})}
	const duration = 100 * time.Minute
	mgr, err := playback.New(playback.Deps{Catalog: f.catalog, Resolver: rs, Engine: silentEngine{server: host}, Transcoder: tr,
		SelectProfile: func(c core.ClientCaps, u *core.User, _ string) core.QualityProfile { return rs.ProfileFor(c, u) },
		NativeProbe: func(_ context.Context, source core.MediaSource) (*core.MediaInfo, error) {
			return &core.MediaInfo{Container: "mkv", Duration: duration, Size: midfilmBytes, BitrateKbps: 5000, Streams: []core.StreamInfo{
				{Index: 0, Type: "video", Codec: "h264", Profile: "high", Width: 1920, Height: 1080},
				{Index: 1, Type: "audio", Codec: "eac3", Channels: 6, Language: "eng", Default: true},
				{Index: 2, Type: "audio", Codec: "eac3", Channels: 6, Language: "fra"},
			}}, nil
		},
	}, cfg, playback.Options{DataDir: t.TempDir(), SessionSurface: func(string) string { return "" },
		SpeedCheckInterval: checks, DirectReadBudget: 5 * time.Second,
		Now: now})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	f.srv.setPlayback(mgr)
	f.srv.setTranscoder(tr)
	f.srv.setVariants(plezySlotVariants{rs, mgr})
	server := httptest.NewServer(f.srv)
	defer server.Close()
	path := "/library/metadata/" + fightClub.Key.String()
	request := func(session, method, target string, header ...string) (int, []byte, error) {
		req, err := http.NewRequest(method, server.URL+target, nil)
		if err != nil {
			t.Error(err)
			return 0, nil, err
		}
		for i, h := 0, append([]string{"X-Plex-Token", ownerToken, "X-Plex-Product", "Plex for Android (TV)", "X-Plex-Platform", "Android",
			"X-Plex-Version", "10.22.0", "X-Plex-Device", "SHIELD Android TV", "X-Plex-Client-Identifier", "tv",
			"X-Plex-Session-Identifier", session,
			"X-Plex-Client-Profile-Extra", "add-direct-play-profile(type=videoProfile&container=mkv&videoCodec=h264&audioCodec=eac3,aac)+add-transcode-target(type=videoProfile&context=streaming&protocol=hls&container=mpegts&videoCodec=h264&audioCodec=aac,eac3)+add-settings(DirectPlayStreamSelection=true)"}, header...); i+1 < len(h); i += 2 {
			req.Header.Set(h[i], h[i+1])
		}
		res, err := server.Client().Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer res.Body.Close()
		var body bytes.Buffer
		_, err = body.ReadFrom(res.Body)
		return res.StatusCode, body.Bytes(), err
	}
	type part struct {
		ID      int64  `xml:"id,attr"`
		Key     string `xml:"key,attr"`
		Streams []struct {
			ID       int64  `xml:"id,attr"`
			Language string `xml:"languageCode,attr"`
		} `xml:"Stream"`
	}
	// play presses Play in a new session and returns the file the answer names.
	play := func(session string, offset int, release string) part {
		t.Helper()
		query := url.Values{"path": {path}, "mediaIndex": {"0"}, "partIndex": {"0"}, "session": {session}, "protocol": {"http"}, "hasMDE": {"1"},
			"directPlay": {"1"}, "directStream": {"1"}, "offset": {fmt.Sprint(offset)}}
		code, body, _ := request(session, http.MethodGet, "/video/:/transcode/universal/decision?"+query.Encode())
		if answer := string(body); code != http.StatusOK || !strings.Contains(answer, `directPlayDecisionCode="1000"`) && !strings.Contains(answer, `mdeDecisionCode="1000"`) &&
			!(checked && strings.Contains(answer, `transcodeDecisionCode="1001"`)) { // not checked to the end yet
			t.Fatalf("%s: the original file does not play: %d\n%s", session, code, body)
		}
		if ps, ok := mgr.SessionFor(ownerUser.ID, "tv", fightClub.Key); !ok || ps.Resolution.Release.ID != release {
			t.Fatalf("%s: plays %+v, want the %s copy", session, ps, release)
		}
		code, body, _ = request(session, http.MethodGet, path)
		var page struct {
			Parts []part `xml:"Video>Media>Part"`
		}
		if err := xml.Unmarshal(body, &page); err != nil || code != http.StatusOK || len(page.Parts) == 0 {
			t.Fatalf("%s: detail HTTP %d, %v\n%s", session, code, err, body)
		}
		return page.Parts[0]
	}
	stop := func(session string) {
		_, _, _ = request(session, http.MethodGet, "/video/:/transcode/universal/stop?session="+session)
	}
	// breaks reads on from the middle until the play is given up.
	breaks := func(session string, file part) {
		t.Helper()
		done := make(chan struct{})
		var code int
		var body []byte
		go func() {
			defer close(done)
			code, body, _ = request(session, http.MethodGet, file.Key, "Range", "bytes=500000-")
		}()
		if !givesUp {
			<-host.waiting
		}
		for waits := true; waits; {
			select {
			case <-done:
				waits = false
			case <-time.After(20 * time.Millisecond):
				ahead.Add(int64(time.Second)) // the clock of the watch over the play
			}
		}
		if code == http.StatusPartialContent && len(body) != 0 {
			t.Fatalf("%s: the silent server delivered %d bytes", session, len(body))
		}
	}

	file := play("one", 0, "first")
	if code, body, _ := request("one", http.MethodGet, file.Key, "Range", "bytes=0-99999"); code != http.StatusPartialContent || len(body) != 100_000 {
		t.Fatalf("file HTTP %d with %d bytes", code, len(body))
	}
	for _, stream := range file.Streams {
		if stream.Language != "fra" {
			continue
		}
		if code, body, _ := request("one", http.MethodPut, fmt.Sprintf("/library/parts/%d?audioStreamID=%d&allParts=1", file.ID, stream.ID)); code != http.StatusOK {
			t.Fatalf("pick HTTP %d %s", code, body)
		}
	}
	const middle = 3_000_000
	file = play("two", middle, "first")
	host.silent.Store(true)
	breaks("two", file)
	stop("two")

	host.asked.Store(0)
	file = play("three", middle, "second")
	if asked := host.asked.Load(); asked != 1 {
		t.Errorf("asked the silent server %d times in one start, want 1", asked)
	}
	if code, body, err := request("three", http.MethodGet, file.Key, "Range", "bytes=500000-"); code != http.StatusPartialContent || len(body) != midfilmBytes-500_000 {
		t.Fatalf("the other copy: HTTP %d with %d bytes, %v", code, len(body), err)
	}
	stop("three")

	// Its server answers again.
	host.silent.Store(false)
	ahead.Add(int64(time.Minute))
	if ps, err := mgr.PrepareExactVariant(context.Background(), &ownerUser, fightClub.Key, core.ClientCaps{ClientID: "other", Protocol: "plex"}, "first"); err != nil || ps.Resolution.Release.ID != "first" {
		t.Errorf("the first copy stays away although its server answers again: %+v, %v", ps, err)
	}
}
