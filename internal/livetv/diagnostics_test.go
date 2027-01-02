package livetv

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type diagnosticBuffer struct {
	mu sync.Mutex
	bytes.Buffer
}

func (b *diagnosticBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.Write(p)
}
func (b *diagnosticBuffer) text() string { b.mu.Lock(); defer b.mu.Unlock(); return b.Buffer.String() }

func TestLiveDiagnosticsRetainProviderFailureAndReleaseResources(t *testing.T) {
	for _, status := range []int{401, 403, 404, 429, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			// The capped 503 retries have a wall-clock budget. Run their
			// deadlines on a held clock with no socket or database I/O in flight.
			if status == 503 {
				db, err := store.OpenPath(t.Context(), filepath.Join(t.TempDir(), "ether.db"))
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				synctest.Test(t, func(t *testing.T) { checkFailedTune(t, status, Options{DB: db}) })
				return
			}
			checkFailedTune(t, status, Options{})
		})
	}
}

func checkFailedTune(t *testing.T, status int, o Options) {
	var requests atomic.Int64
	const upstream = "http://provider.invalid"
	o.HTTPClient = &http.Client{Transport: lifecycleTransport(func(r *http.Request) (*http.Response, error) {
		requests.Add(1)
		w := httptest.NewRecorder()
		http.Error(w, "SECRET_PROVIDER_BODY", status)
		res := w.Result()
		res.Request = r
		return res, nil
	})}
	var logs diagnosticBuffer
	o.Logger = slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s := testService(t, o)
	if status == 503 {
		s.inputRelay.host = "127.0.0.1:1"
		s.inputRelay.grants = map[[sha256.Size]byte]*inputGrant{}
		s.inputRelay.bySess = map[*session]*inputGrant{}
	}
	ctx := context.Background()
	_, err := s.ImportSource(ctx, Source{ID: "provider", Name: "Provider", MaxConnections: 1, Playlist: "#EXTM3U\n#EXTINF:-1,Test\n" + upstream + "/SECRET_USER/SECRET_PASSWORD/1.ts?token=SECRET_TOKEN\n"})
	if err != nil {
		t.Fatal(err)
	}
	channels, _ := s.Channels(ctx)
	check := func() error {
		t.Helper()
		before := requests.Load()
		_, err := s.Tune(ctx, &core.User{ID: 1}, channels[0].ID, core.ClientCaps{ClientID: "test-tv"})
		var detail *TuneError
		if !errors.As(err, &detail) || detail.UpstreamStatus != status || !errors.Is(err, core.ErrNotAvailable) {
			t.Fatalf("lost upstream evidence: %#v", err)
		}
		want := int64(1)
		if status == 503 {
			want = 4
		}
		if got := requests.Load() - before; got != want {
			t.Errorf("provider requests = %d, want %d", got, want)
		}
		if n := len(s.ViewingSessions()); n != 0 {
			t.Errorf("leaked %d sessions", n)
		}
		if n := s.inputRelay.taps.open("provider"); n != 0 {
			t.Errorf("leaked %d taps", n)
		}
		return err
	}
	err = check()
	text := logs.text()
	for _, secret := range []string{"SECRET_USER", "SECRET_PASSWORD", "SECRET_TOKEN", "SECRET_PROVIDER_BODY", upstream} {
		if strings.Contains(text, secret) || strings.Contains(err.Error(), secret) {
			t.Fatalf("credential exposed: %s", secret)
		}
	}
	var sessionID string
	seen := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
		var record map[string]any
		if json.Unmarshal([]byte(line), &record) != nil {
			t.Fatal("invalid diagnostic record")
		}
		msg, _ := record["msg"].(string)
		seen[msg] = true
		if id, ok := record["session"].(string); ok {
			if sessionID == "" {
				sessionID = id
			}
			if id != sessionID {
				t.Fatal("lost tune correlation")
			}
		}
		if msg == "live tune failed" && record["upstream_status"] != float64(status) {
			t.Fatal("final tune event lost provider status")
		}
	}
	for _, msg := range []string{"live tune started", "live source attempt failed", "live session resources released", "live tune failed"} {
		if !seen[msg] {
			t.Fatalf("missing %s", msg)
		}
	}
	// A new press asks the provider again; the door alone sets the pace.
	s.inputRelay.door.inputs = nil
	check()
}

func TestLiveDiagnosticsNeverPrintTransportErrors(t *testing.T) {
	inner := &net.DNSError{Name: "SECRET_HOST", Err: "SECRET_PROVIDER_RESPONSE"}
	raw := &url.Error{Op: "Get", URL: "https://SECRET_USER:SECRET_PASSWORD@example.invalid/SECRET_PATH", Err: inner}
	detail := Diagnose("upstream_headers", raw)
	if detail.Code != "dns" || !errors.Is(detail, inner) || strings.Contains(detail.Error(), "SECRET") {
		t.Fatal("unsafe or unclassified transport failure")
	}
	for _, tc := range []struct {
		err  error
		code string
	}{{context.Canceled, "cancelled"}, {context.DeadlineExceeded, "timeout"}, {ErrProviderBusy, "provider_busy"}, {ErrProviderPaced, "provider_paced"}, {core.ErrStreamLimit, "stream_limit"}} {
		d := Diagnose("tune", tc.err)
		if d.Code != tc.code || !errors.Is(d, tc.err) {
			t.Fatalf("lost classification %s", tc.code)
		}
	}
}

func TestLiveMediaDiagnosticsRequireDeliveredBytesAndBoundFailures(t *testing.T) {
	var logs diagnosticBuffer
	s := testService(t, Options{Logger: slog.New(slog.NewJSONHandler(&logs, nil))})
	ss := &session{info: SessionInfo{ID: "session", Channel: Channel{ID: "channel"}}}
	for range 3 {
		rec := httptest.NewRecorder()
		observed := s.observeMedia(rec, ss)
		http.Error(observed, "unavailable", 503)
		observed.done()
		if rec.Code != 503 || rec.Body.String() != "unavailable\n" {
			t.Fatal("observation altered error response")
		}
	}
	empty := s.observeMedia(httptest.NewRecorder(), ss)
	empty.WriteHeader(200)
	empty.done()
	if ss.firstMediaDelivered {
		t.Fatal("failed or empty response counted as delivered media")
	}
	for range 2 {
		rec := httptest.NewRecorder()
		observed := s.observeMedia(rec, ss)
		observed.Header().Set("Content-Type", "video/mp2t")
		observed.WriteHeader(206)
		observed.Write([]byte("media-bytes"))
		observed.Flush()
		observed.done()
		if rec.Code != 206 || rec.Body.String() != "media-bytes" || !rec.Flushed {
			t.Fatal("observation altered media response")
		}
	}
	text := logs.text()
	if strings.Count(text, "live media response failed") != 1 || strings.Count(text, "live first media response delivered") != 1 {
		t.Fatal("media evidence missing or repeated warnings unbounded")
	}
}

func TestLivePathUsesInputFacts(t *testing.T) {
	var log bytes.Buffer
	s := &Service{o: Options{Logger: slog.New(slog.NewJSONHandler(&log, nil))}}
	source := &core.MediaInfo{Streams: []core.StreamInfo{
		{Type: "video", Codec: "hevc", Height: 1080, BitDepth: 10},
		{Type: "audio", Index: 1, Codec: "mp2"},
		{Type: "audio", Index: 2, Codec: "ac3"},
	}}
	d := core.Decision{Container: "mpegts", VideoCodec: "h264", AudioCodec: "aac", AudioStream: 2}
	check := func(want map[string]any) {
		t.Helper()
		log.Reset()
		s.logPlaybackPath(&session{}, source, d)
		var row map[string]any
		if err := json.Unmarshal(log.Bytes(), &row); err != nil {
			t.Fatal(err)
		}
		for key, value := range want {
			if row[key] != value {
				t.Errorf("want %s=%v in %s", key, value, log.String())
			}
		}
	}
	check(map[string]any{"source_video_codec": "hevc", "source_height": float64(1080), "source_bit_depth": float64(10), "source_audio_codec": "ac3", "source_interlaced": nil, "video_codec": "h264", "video_copy": false})
	d.VideoCopy = true
	source.Streams[0].FieldOrder = "progressive"
	check(map[string]any{"source_interlaced": false, "video_codec": "hevc", "video_copy": true, "audio_copy": false})
	source, d = nil, core.Decision{VideoCopy: true, AudioCopy: true}
	check(map[string]any{"video_codec": nil, "audio_codec": nil, "video_copy": true, "audio_copy": true})
	d = core.Decision{}
	check(map[string]any{"video_codec": nil, "source_height": nil, "video_copy": nil, "audio_copy": nil})
}
