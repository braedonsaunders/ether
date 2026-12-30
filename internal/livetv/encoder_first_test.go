package livetv

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// slowKeyProvider sends a channel with a full picture every five seconds, and
// counts the lines opened to it.
func slowKeyProvider(t *testing.T, codec string) (*httptest.Server, *providerLines) {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}
	lines := new(providerLines)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lines.Add(1)
		now := lines.open.Add(1)
		defer lines.open.Add(-1)
		for most := lines.most.Load(); now > most && !lines.most.CompareAndSwap(most, now); most = lines.most.Load() {
		}
		cmd := exec.CommandContext(r.Context(), ffmpeg, "-hide_banner", "-loglevel", "error", "-re",
			"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=25", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
			"-c:v", codec, "-pix_fmt", "yuv420p", "-b:v", "400k", "-bf", "0", "-g", "125", "-keyint_min", "125", "-sc_threshold", "0",
			"-c:a", "aac", "-b:a", "96k", "-ac", "2", "-f", "mpegts", "-flush_packets", "1", "pipe:1")
		cmd.Stdout = flushWriter{w}
		w.Header().Set("Content-Type", "video/mp2t")
		_ = cmd.Run()
	}))
	t.Cleanup(func() { up.CloseClientConnections(); up.Close() })
	return up, lines
}

// providerLines counts the lines opened, those open now, and the most at once.
type providerLines struct {
	atomic.Int32
	open, most atomic.Int32
}

type flushWriter struct{ w http.ResponseWriter }

func (f flushWriter) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	f.w.(http.Flusher).Flush()
	return n, err
}

// oneEncoder is a server with room for a single conversion.
func oneEncoder(t *testing.T) *transcode.Manager { return encoders(t, 1) }

func encoders(t *testing.T, limit int) *transcode.Manager {
	t.Helper()
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " not installed")
		}
	}
	m, err := transcode.New(config.Transcode{TempDir: t.TempDir(), HWAccel: "none", MaxTranscodes: limit}, slog.New(slog.NewTextHandler(io.Discard, nil)), transcode.WithoutHWDetection())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	return m
}

// A channel with a history of trouble plays copied where no encoder is free, over one
// line. Only somebody who can't take its picture is told that the
// server is full, or that a recording has the encoder: it goes on.
func TestAFullServerCopiesWhatNeedsNoEncoder(t *testing.T) {
	for _, tc := range []struct {
		name      string
		codec     string
		product   string
		evidence  SourceEvidence
		convert   bool // the owner has the channel always converted
		recording bool // a recording holds the encoder
		plays     bool
		copied    bool
		lines     int32
	}{
		{name: "a full picture every 5 s", codec: "libx264", evidence: SourceEvidence{KeyframeGap: 5 * time.Second}, plays: true, copied: true, lines: 1},
		{name: "damage", codec: "libx264", evidence: SourceEvidence{DamageEvents: 30, Stalls: 1}, plays: true, copied: true, lines: 1},
		{name: "a recording goes on", codec: "libx264", evidence: SourceEvidence{KeyframeGap: 5 * time.Second}, recording: true, plays: true, copied: true, lines: 1},
		{name: "the viewer can't take the picture", codec: "mpeg2video", evidence: SourceEvidence{KeyframeGap: 5 * time.Second}, lines: 1},
		{name: "a recording keeps its encoder", codec: "mpeg2video", evidence: SourceEvidence{KeyframeGap: 5 * time.Second}, recording: true, lines: 1},
		{name: "pieces too long for Plex Web", codec: "libx264", product: "Plex Web", evidence: SourceEvidence{KeyframeGap: 5 * time.Second}, lines: 1},
		{name: "a recording keeps its encoder from Plex Web", codec: "libx264", product: "Plex Web", evidence: SourceEvidence{KeyframeGap: 5 * time.Second}, recording: true, lines: 1},
		{name: "the same pieces for another app", codec: "libx264", product: "Jellyfin Web", evidence: SourceEvidence{KeyframeGap: 5 * time.Second}, plays: true, copied: true, lines: 1},
		{name: "always converted", codec: "libx264", convert: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			up, lines := slowKeyProvider(t, tc.codec)
			spy := &spyLiveTranscoder{Manager: oneEncoder(t)}
			owner := &core.User{ID: 1, IsOwner: true}
			s := testDVRViewerService(t, Options{Transcoder: spy, HTTPClient: up.Client(), InputUser: func(context.Context) (*core.User, error) { return owner, nil }})
			c, err := s.SaveChannel(t.Context(), Channel{Name: "One", Number: "1", Kind: "iptv", Enabled: true, Transcode: tc.convert, StreamURL: up.URL + "/one.ts"})
			if err != nil {
				t.Fatal(err)
			}
			if err := normalizeStreamSources(&c); err != nil {
				t.Fatal(err)
			}
			tc.evidence.Media = time.Minute
			s.noteSourceEvidence(c.ID, c.StreamSources[0], tc.evidence)
			busy, err := spy.ReserveChannelEncoder(t.Context(), transcode.ChannelWork{Codec: "h264", Height: 720, FPSNum: 25, FPSDen: 1}, "")
			if err != nil {
				t.Fatal(err)
			}
			defer busy.Release()
			var recording *session
			if tc.recording {
				recording = &session{info: SessionInfo{ID: "recording", UserID: 2}, ready: true, ctx: t.Context(), cancel: busy.Release,
					owned: &ownedLease{tl: newSyntheticRelayTimeline(time.Now, 2*time.Second), relay: &relayProducer{}, release: func() {}}}
				s.mu.Lock()
				s.sessions[recording.info.ID] = recording
				s.mu.Unlock()
				rec := &dvrRecorder{d: s.recorder, userID: 2}
				rec.running.Store(true)
				recording.recorder = rec
				rec.session.Store(&recording.info.ID)
				s.recorder.mu.Lock()
				s.recorder.active["job"] = rec
				s.recorder.mu.Unlock()
				defer func() {
					s.recorder.mu.Lock()
					delete(s.recorder.active, "job")
					s.recorder.mu.Unlock()
					s.mu.Lock()
					delete(s.sessions, recording.info.ID)
					s.mu.Unlock()
				}()
			}

			info, err := s.Tune(t.Context(), owner, c.ID, core.ClientCaps{ClientID: "tv", Product: tc.product, VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}, HLSContainers: []string{"mpegts"}})
			if tc.plays != (err == nil) {
				t.Fatalf("tuned with %v", err)
			}
			if err != nil && Diagnose("tune", err).Code != "playback_capacity" {
				t.Fatalf("the viewer is told %q: %v", Diagnose("tune", err).Code, err)
			}
			if err == nil {
				defer s.Stop(context.Background(), info.ID, owner)
				requests, encoders := spy.snapshot()
				if relayed := len(requests) > 0; tc.copied && (encoders != 0 || !relayed || !requests[len(requests)-1].Decision.VideoCopy) ||
					!tc.copied && encoders == 0 && (!relayed || requests[len(requests)-1].Decision.VideoCopy) {
					t.Fatalf("%d encoders of the shared output, then %+v", encoders, requests)
				}
			}
			if got := lines.Load(); tc.lines > 0 && got != tc.lines || !tc.plays && got > tc.lines {
				t.Fatalf("%d lines opened at the provider", got)
			}
			if tc.recording && err != nil && !errors.As(err, new(*core.RecordingHoldsError)) {
				t.Fatalf("the viewer isn't told of the recording: %v", err)
			}
			if recording != nil && recording.isClosed() {
				t.Fatalf("the recording ended: %v", recording.isClosed())
			}
		})
	}
}

// Plex Web opened every copy cut each 4 s, and seldom one cut each 6 s.
func TestOnlyPlexWebFindsPiecesTooLong(t *testing.T) {
	s := testService(t, Options{})
	c := testChannel()
	for _, tc := range []struct {
		product string
		gap     time.Duration
		long    bool
	}{{"Plex Web", 4 * time.Second, false}, {"Plex Web", 6 * time.Second, true}, {"Plex Web", 0, false}, {"Jellyfin Web", 10 * time.Second, false}} {
		src := StreamSource{ID: tc.gap.String()}
		s.noteSourceEvidence(c.ID, src, SourceEvidence{Media: time.Minute, KeyframeGap: tc.gap})
		ss := &session{info: SessionInfo{Channel: c}, inputSource: src, caps: core.ClientCaps{Product: tc.product}}
		if got := s.piecesTooLong(ss, core.MediaInfo{}); got != tc.long {
			t.Errorf("%s, a full picture every %v: too long is %v", tc.product, tc.gap, got)
		}
	}
}

// probedManager answers the probe itself.
type probedManager struct {
	*transcode.Manager
	info *core.MediaInfo
}

func (m probedManager) ProbeLive(context.Context, string) (*core.MediaInfo, error) {
	if m.info == nil {
		return nil, core.ErrNotAvailable
	}
	return m.info, nil
}

// The encoder is taken before the provider is asked, and given back however that
// opening ends: every one of the twenty finds the only encoder free.
func TestARefusedOpeningGivesItsEncoderBack(t *testing.T) {
	video := func(v core.StreamInfo) *core.MediaInfo {
		v.Type = "video"
		return &core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{v, {Type: "audio", Codec: "aac", Channels: 2, SampleRate: 48000}}}
	}
	for _, tc := range []struct {
		name string
		info *core.MediaInfo
		code string
		gone bool // the viewer leaves while the provider is asked
		http int
	}{
		{name: "the provider refuses", http: http.StatusForbidden},
		{name: "the viewer is gone", gone: true},
		{name: "4K", info: video(core.StreamInfo{Codec: "hevc", Width: 3840, Height: 2160}), code: steadyRefusedUHD},
		{name: "HDR", info: video(core.StreamInfo{Codec: "hevc", Width: 1920, Height: 1080, ColorTransfer: "smpte2084"}), code: steadyRefusedHDR},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m := oneEncoder(t)
			var leave atomic.Pointer[context.CancelFunc]
			var asked, held atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				asked.Add(1)
				held.Add(int32(m.EncodingCount()))
				if tc.gone {
					(*leave.Load())()
					<-r.Context().Done()
					return
				}
				if tc.http != 0 {
					w.WriteHeader(tc.http)
					return
				}
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
				_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\nseg.ts\n")
			}))
			defer up.Close()
			s := testService(t, Options{Transcoder: probedManager{m, tc.info}, HTTPClient: up.Client()})
			c, err := s.SaveChannel(t.Context(), Channel{Name: "One", Number: "1", Kind: "iptv", Enabled: true, StreamURL: up.URL + "/one"})
			if err != nil {
				t.Fatal(err)
			}
			for i := range 20 {
				ctx, cancel := context.WithCancel(t.Context())
				leave.Store(&cancel)
				admitted, code, _, err := s.admitSteady(ctx, c)
				cancel()
				if admitted != nil || code != tc.code || code == "" && (err == nil || errors.Is(err, transcode.ErrTooManyTranscodes)) {
					t.Fatalf("opening %d: %+v %q %v", i, admitted, code, err)
				}
				if n := m.EncodingCount(); n != 0 {
					t.Fatalf("opening %d left %d encoders taken", i, n)
				}
			}
			if asked.Load() == 0 || held.Load() != asked.Load() {
				t.Fatalf("the provider was asked %d times, %d of them with an encoder", asked.Load(), held.Load())
			}
		})
	}
}

var tvBox = core.ClientCaps{VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}, HLSContainers: []string{"mpegts"}}

// oneLineChannel is a channel of an account that allows a single line. The owner may have
// it always converted.
func oneLineChannel(t *testing.T, codec string, limit int, always bool) (*Service, Channel, *transcode.Manager, *providerLines) {
	t.Helper()
	up, lines := slowKeyProvider(t, codec)
	m := encoders(t, limit)
	owner := &core.User{ID: 1, IsOwner: true}
	s := testDVRViewerService(t, Options{Transcoder: m, HTTPClient: up.Client(), InputUser: func(context.Context) (*core.User, error) { return owner, nil }})
	if _, err := s.ImportSource(t.Context(), Source{ID: "account", Name: "Account", Playlist: "#EXTM3U\n#EXTINF:-1,One\n" + up.URL + "/one.ts\n"}); err != nil {
		t.Fatal(err)
	}
	entry, err := s.sourceEntry(t.Context(), "account")
	if err != nil {
		t.Fatal(err)
	}
	entry.limit = 1
	s.setSourceEntry("account", entry)
	channels, err := s.Channels(t.Context())
	if err != nil || len(channels) != 1 {
		t.Fatalf("%d channels, %v", len(channels), err)
	}
	c := channels[0]
	if err := normalizeStreamSources(&c); err != nil {
		t.Fatal(err)
	}
	if always {
		c.Transcode = true
		if c, err = s.SaveChannel(t.Context(), c); err != nil {
			t.Fatal(err)
		}
	}
	return s, c, m, lines
}

func firstPlaylist(t *testing.T, s *Service, id string, u *core.User) int {
	t.Helper()
	rec := httptest.NewRecorder()
	s.ServePlaylist(rec, httptest.NewRequest(http.MethodGet, "/index.m3u8", nil), id, u)
	return rec.Code
}

// Two people press the same channel at once. Whoever finds no encoder waits for the
// other's start and joins it: both see the channel over one line, and no recording ends.
func TestTwoPressesShareTheLastEncoder(t *testing.T) {
	for _, tc := range []struct {
		name     string
		codec    string
		always   bool
		limit    int
		encoders int
	}{
		{"always converted", "libx264", true, 1, 1},
		{"a picture they can't take", "mpeg2video", false, 1, 1},
		{"room for both", "libx264", true, 2, 1},
		{"a picture they can take", "libx264", false, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, c, m, lines := oneLineChannel(t, tc.codec, tc.limit, tc.always)
			recording := &session{info: SessionInfo{ID: "recording", UserID: 9}, ready: true, ctx: t.Context(), cancel: func() {},
				owned: &ownedLease{tl: newSyntheticRelayTimeline(time.Now, 2*time.Second), relay: &relayProducer{}, release: func() {}}}
			s.mu.Lock()
			s.sessions[recording.info.ID] = recording
			s.mu.Unlock()
			rec := &dvrRecorder{d: s.recorder, userID: 9}
			rec.session.Store(&recording.info.ID)
			s.recorder.mu.Lock()
			s.recorder.active["job"] = rec
			s.recorder.mu.Unlock()
			defer func() {
				s.recorder.mu.Lock()
				delete(s.recorder.active, "job")
				s.recorder.mu.Unlock()
				s.mu.Lock()
				delete(s.sessions, recording.info.ID)
				s.mu.Unlock()
			}()

			var infos [2]SessionInfo
			var errs [2]error
			var wg sync.WaitGroup
			for i := range infos {
				wg.Go(func() {
					caps := tvBox
					caps.ClientID = "tv" + string(rune('a'+i))
					infos[i], errs[i] = s.Tune(t.Context(), &core.User{ID: int64(i + 2)}, c.ID, caps)
				})
				time.Sleep(100 * time.Millisecond)
			}
			wg.Wait()
			for i := range infos {
				if errs[i] != nil {
					t.Fatalf("viewer %d: %v", i, errs[i])
				}
				if code := firstPlaylist(t, s, infos[i].ID, &core.User{ID: int64(i + 2)}); code != http.StatusOK {
					t.Fatalf("viewer %d got %d", i, code)
				}
			}
			if lines.most.Load() != 1 || m.EncodingCount() != tc.encoders || recording.isClosed() {
				t.Fatalf("%d lines at once, %d encoders, recording ended %v", lines.most.Load(), m.EncodingCount(), recording.isClosed())
			}
			s.steadyStartMu.Lock()
			defer s.steadyStartMu.Unlock()
			if len(s.steadyStarts) != 0 {
				t.Fatal("a start is still noted")
			}
		})
	}
}

// One person presses, leaves and presses the same channel again while the opening they
// left still holds the only encoder. A press ends the opening of the same device, if the
// app says which device it is; without that the second press waits for the first.
func TestAPressAfterALeftOnePlays(t *testing.T) {
	for _, tc := range []struct {
		name     string
		always   bool
		nameless bool // the app names no device, and the first press is left a second later
	}{
		{name: "ordinary"},
		{name: "always converted", always: true},
		{name: "ordinary, no device named", nameless: true},
		{name: "always converted, no device named", always: true, nameless: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			codec := "mpeg2video" // these viewers can't take it
			if tc.always {
				codec = "libx264"
			}
			s, c, m, lines := oneLineChannel(t, codec, 1, tc.always)
			u, caps := &core.User{ID: 2}, tvBox
			if !tc.nameless {
				caps.ClientID = "tv"
			}
			pressed, leave := context.WithCancel(t.Context())
			defer leave()
			first := make(chan error, 1)
			go func() {
				_, err := s.Tune(pressed, u, c.ID, caps)
				first <- err
			}()
			opening := func() bool {
				s.steadyStartMu.Lock()
				defer s.steadyStartMu.Unlock()
				return len(s.steadyStarts) == 1
			}
			for deadline := time.Now().Add(time.Minute); !opening(); time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the first press never took the encoder")
				}
			}
			if tc.nameless {
				time.AfterFunc(time.Second, leave)
			} else {
				leave()
				time.Sleep(100 * time.Millisecond)
			}
			info, err := s.Tune(t.Context(), u, c.ID, caps)
			if err != nil {
				t.Fatal(err)
			}
			if code := firstPlaylist(t, s, info.ID, u); code != http.StatusOK {
				t.Fatalf("the second press got %d", code)
			}
			if err := <-first; err == nil {
				t.Log("the first press had its picture before it was left")
			}
			for deadline := time.Now().Add(time.Minute); lines.open.Load() != 1 || m.EncodingCount() != 1; time.Sleep(5 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("%d lines open, %d encoders", lines.open.Load(), m.EncodingCount())
				}
			}
		})
	}
}

// Another size of a running channel needs an encoder of its own. Without one it is
// copied from the line that is open already.
func TestAnotherSizeWithoutAnEncoderSharesTheLine(t *testing.T) {
	s, c, m, lines := oneLineChannel(t, "libx264", 1, false)
	busy, err := m.ReserveChannelEncoder(t.Context(), transcode.ChannelWork{Codec: "h264", Height: 720, FPSNum: 25, FPSDen: 1}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Release()
	for i, height := range []int{0, 360} {
		caps, u := tvBox, &core.User{ID: int64(i + 2)}
		caps.ClientID, caps.MaxHeight = "tv"+string(rune('a'+i)), height
		info, err := s.Tune(t.Context(), u, c.ID, caps)
		if err != nil {
			t.Fatalf("height %d: %v", height, err)
		}
		if code := firstPlaylist(t, s, info.ID, u); code != http.StatusOK {
			t.Fatalf("height %d got %d", height, code)
		}
	}
	if lines.Load() != 1 {
		t.Fatalf("%d lines opened", lines.Load())
	}
}

// A web page gets no damaged piece of a copy and leaves it sooner than a TV (webPlayer), so
// the two never share an output. They share the provider's line below it.
func TestAWebPageAndATVShareTheLineNotTheOutput(t *testing.T) {
	s, c, _, lines := oneLineChannel(t, "libx264", 1, false)
	page := tvBox
	page.Product = "Jellyfin Web"
	for i, caps := range []core.ClientCaps{tvBox, page} {
		u := &core.User{ID: int64(i + 2)}
		caps.ClientID = fmt.Sprint("viewer-", i)
		info, err := s.Tune(t.Context(), u, c.ID, caps)
		if err != nil {
			t.Fatalf("viewer %d: %v", i, err)
		}
		if code := firstPlaylist(t, s, info.ID, u); code != http.StatusOK {
			t.Fatalf("viewer %d got %d", i, code)
		}
	}
	web := map[bool]int{}
	s.direct.mu.Lock()
	for _, sh := range s.direct.relays {
		web[sh.p.web] += sh.refs
	}
	s.direct.mu.Unlock()
	if web[false] != 1 || web[true] != 1 {
		t.Fatalf("viewers per sort of output: %v", web)
	}
	if lines.Load() != 1 {
		t.Fatalf("%d lines opened", lines.Load())
	}
}

// The output of somebody who watches ends, and its encoder goes to another. The
// refusal holds for that moment only: the picture is back without a new press.
func TestAViewerComesBackOnceAnEncoderIsFree(t *testing.T) {
	for _, tc := range []struct {
		name   string
		codec  string
		always bool
	}{
		{"always converted", "libx264", true},
		{"converted after the direct start", "mpeg2video", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, c, m, _ := oneLineChannel(t, tc.codec, 1, tc.always)
			u := &core.User{ID: 2}
			info, err := s.Tune(t.Context(), u, c.ID, tvBox)
			if err != nil {
				t.Fatal(err)
			}
			b := s.broadcasts.running(broadcastKey{channelID: c.ID})
			if b == nil {
				t.Fatal("the channel isn't converted")
			}
			b.cancel()
			// An encoder is asked for until the ended output has given it back.
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			var busy *transcode.ChannelGrant
			for busy == nil {
				if busy, err = m.ReserveChannelEncoder(ctx, transcode.ChannelWork{Codec: "h264", Height: 720, FPSNum: 25, FPSDen: 1}, ""); err != nil && !errors.Is(err, transcode.ErrTooManyTranscodes) {
					t.Fatal(err)
				}
				time.Sleep(time.Millisecond)
			}
			defer busy.Release()
			s.mu.Lock()
			ss := s.sessions[info.ID]
			s.mu.Unlock()
			rejoin := func() error { // what the player's next request does
				ss.mu.Lock()
				stale := ss.broadcast
				ss.mu.Unlock()
				<-s.ensureBroadcastRejoin(ss, stale)
				ss.mu.Lock()
				defer ss.mu.Unlock()
				return ss.rejoinErr
			}
			if err := rejoin(); !errors.Is(err, errSteadyRefused) && !errors.Is(err, transcode.ErrTooManyTranscodes) {
				t.Fatalf("without an encoder: %v", err)
			}
			busy.Release()
			if err := rejoin(); err != nil {
				t.Fatalf("locked out: %v", err)
			}
			if code := firstPlaylist(t, s, info.ID, u); code != http.StatusOK {
				t.Fatalf("the playlist says %d", code)
			}
		})
	}
}
