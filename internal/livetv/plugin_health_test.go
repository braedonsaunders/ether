package livetv

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/mediaproc"
)

func TestDeniedPluginGrantDoesNotRestTheInput(t *testing.T) {
	m, ffmpeg := steadyBridgeTestManager(t)
	input := filepath.Join(t.TempDir(), "input.ts")
	if out, err := mediaproc.CommandContext(t.Context(), time.Minute, ffmpeg, "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=128x72:rate=25", "-f", "lavfi", "-i", "sine=sample_rate=48000",
		"-t", "90", "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-g", "25", "-b:v", "400k", "-c:a", "aac", "-muxrate", "800k", "-f", "mpegts", input).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v %s", err, out)
	}
	media, err := os.ReadFile(input)
	if err != nil {
		t.Fatal(err)
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/one.m3u8" {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:1\n")
			for i := range 10 {
				fmt.Fprintf(w, "#EXTINF:4,\n/piece.ts?n=%d\n", i)
			}
			return
		}
		w.Header().Set("Content-Type", "video/mp2t")
		if r.URL.Path == "/piece.ts" {
			_, _ = w.Write(media[:2128*188])
			return
		}
		for began, n := time.Now(), 0; r.Context().Err() == nil; time.Sleep(20 * time.Millisecond) {
			due := min(len(media), int((time.Since(began).Seconds()+2)*100_000)/188*188)
			if due > n {
				if _, err := w.Write(media[n:due]); err != nil {
					return
				}
				w.(http.Flusher).Flush()
				n = due
			}
		}
	}))
	defer up.Close()

	user := &core.User{ID: 1, IsOwner: true}
	caps := core.ClientCaps{ClientID: "tv", Protocol: "plex", Product: "Plex for Android (TV)", Platform: "Android", VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"},
		HLSContainers: []string{"mpegts"}, MaxHeight: 1080, MaxBitrateKbps: 8000}
	for _, tc := range []struct {
		name      string
		path      string
		adult     bool
		converted bool
	}{
		{"TS copied", "/one.ts", false, false},
		{"TS converted", "/one.ts", false, true},
		{"HLS copied", "/one.m3u8", false, false},
		{"HLS converted", "/one.m3u8", false, true},
		{"adult consent", "/one.ts", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testService(t, Options{
				HTTPClient: up.Client(), Transcoder: m, Stability: func() string { return stabilityBalanced },
			})
			group := "General"
			if tc.adult {
				group = "Adult 18+"
			}
			if _, err := s.ImportSource(t.Context(), Source{ID: "provider", Name: "P", MaxConnections: 2, Playlist: "#EXTM3U\n#EXTINF:-1 tvg-id=\"a\" group-title=\"" + group + "\",One\n" + up.URL + tc.path + "\n"}); err != nil {
				t.Fatal(err)
			}
			own, err := s.SourceChannels(t.Context(), "provider")
			if err != nil || len(own) != 1 {
				t.Fatalf("%d channels: %v", len(own), err)
			}
			var granted atomic.Bool
			s.SetPluginLiveTVAuthorizer(func(context.Context, string, string) (bool, bool) {
				return tc.adult || granted.Load(), granted.Load()
			})
			ref := FormatLiveTVRefURL("provider", "ch:"+own[0].ID)
			if s.LiveTVRefTargetsAdult(t.Context(), ref) != tc.adult {
				t.Fatal("wrong adult classification on the provider channel")
			}
			theirs := savePluginTestChannel(t, s, Channel{ID: "theirs", SourceID: insertPluginOwnedSource(t, s, "plugin", false).ID, Name: "Theirs", Number: "1001", Kind: "iptv", Enabled: true,
				ProviderAdult: tc.adult, Transcode: tc.converted, StreamURL: ref, StreamSources: []StreamSource{{ID: "in", URL: ref, Enabled: true, AuthSourceID: "provider"}}})
			owners, err := s.Tune(t.Context(), user, own[0].ID, caps)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Stop(t.Context(), owners.ID, user)
			other := caps
			other.ClientID = "bedroom"
			if _, err := s.Tune(t.Context(), user, theirs.ID, other); err == nil {
				t.Error("opened without permission")
			}
			src := theirs.StreamSources[0]
			status := s.sourceStatus(theirs.ID, src)
			history, _ := s.sourceHistory(theirs.ID, src)
			if status.Failures != 0 || !status.RetryAfter.IsZero() || history.OpenFailures != 0 || s.sourceStopped(theirs.ID, src) {
				t.Errorf("permission refusal counted against the input: %+v, failed opens %d", status, history.OpenFailures)
			}
			if _, err := s.Session(t.Context(), owners.ID, user); err != nil {
				t.Errorf("the owner's session ended: %v", err)
			}
			granted.Store(true)
			resumed, err := s.Tune(t.Context(), user, theirs.ID, other)
			if err != nil {
				t.Fatalf("permission restored: %v", err)
			}
			_ = s.Stop(t.Context(), resumed.ID, user)
		})
	}
}

func TestOldPluginRefFailureDoesNotDelayTheChannel(t *testing.T) {
	s := testService(t, Options{})
	ref := StreamSource{ID: "ref", Enabled: true, URL: FormatLiveTVRefURL("provider", "ch:one"), AuthSourceID: "provider"}
	backup := StreamSource{ID: "backup", Enabled: true, URL: "https://provider.example/tv.ts", Priority: 1}
	c := Channel{ID: "plugin", Kind: "iptv", StreamURL: ref.URL, StreamSources: []StreamSource{ref, backup}, OwnerStreamSources: true}
	now := s.o.Now()
	old := SourceHistory{
		Key: stableID(c.ID, ref.ID, ref.URL), ChannelID: c.ID, SourceID: ref.ID, Updated: now,
		Failures: 1, OpenFailures: 1, RetryAfter: now.Add(time.Minute), LastError: "unavailable", LastErrorAt: now,
	}
	if err := s.history.write(t.Context(), s.o.DB, []SourceHistory{old}); err != nil {
		t.Fatal(err)
	}
	if err := s.history.load(t.Context(), s.o.DB); err != nil {
		t.Fatal(err)
	}
	s.history.seedHealth()
	h, _ := s.sourceHistory(c.ID, ref)
	if got := s.orderedSourceCandidates(c); len(got) != 2 || got[0].ID != ref.ID || h.Failures != 0 || h.OpenFailures != 0 {
		t.Fatalf("old refusal still counts: order %v, history %+v", got, h)
	}
	// A real upstream failure after resolution still counts for this input.
	opened := ref
	opened.streamOpenURL, opened.URL = ref.URL, "https://provider.example/one.ts"
	s.recordSourceHealth(c.ID, opened, providerResponseError(503), false)
	current, _ := s.sourceHistory(c.ID, ref)
	if current.Failures != 1 || current.OpenFailures != 1 || current.LastError != "upstream" {
		t.Fatalf("provider failure not distinguished from old denial: %+v", current)
	}
	if got := s.orderedSourceCandidates(c); len(got) != 2 || got[0].ID != backup.ID {
		t.Fatalf("provider failure ignored: %v", got)
	}
}
