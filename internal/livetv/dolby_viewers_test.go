package livetv

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// A player that takes no Dolby sound gets an AC-3 channel with stereo AAC and its picture
// copied, from the connection that runs already. Whoever watches beside it and takes
// Dolby keeps it, whether that one came first or second.
func TestOneChannelWithAndWithoutDolby(t *testing.T) {
	for name, devices := range map[string][]string{"without first": {"stick", "television"}, "joining one with Dolby": {"television", "stick"}} {
		t.Run(name, func(t *testing.T) { withAndWithoutDolby(t, devices) })
	}
}

func withAndWithoutDolby(t *testing.T, devices []string) {
	ff, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip(err)
	}
	fp, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip(err)
	}
	dir := t.TempDir()
	clip := filepath.Join(dir, "source.ts")
	if out, err := exec.CommandContext(t.Context(), ff, "-v", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=30", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
		"-t", "8", "-c:v", "libx264", "-threads", "1", "-preset", "ultrafast", "-g", "30", "-pix_fmt", "yuv420p", "-c:a", "ac3", "-ac", "2", "-f", "mpegts", clip).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v %s", err, out)
	}
	var connections atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connections.Add(1)
		// An endless channel at the speed it plays.
		feed := exec.CommandContext(r.Context(), ff, "-v", "error", "-re", "-stream_loop", "-1", "-i", clip, "-c", "copy", "-f", "mpegts", "-")
		w.Header().Set("Content-Type", "video/mp2t")
		feed.Stdout = w
		_ = feed.Run()
	}))
	// Closed after the service, which reads from it until then.
	t.Cleanup(up.Close)
	manager, err := transcode.New(config.Transcode{FFmpegPath: ff, FFprobePath: fp, TempDir: filepath.Join(dir, "out"), HWAccel: "none"}, slog.New(slog.NewTextHandler(io.Discard, nil)), transcode.WithoutHWDetection())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { manager.Close() })
	viewer := &core.User{ID: 1, IsOwner: true}
	s := testService(t, Options{Transcoder: consoleHost{manager}})
	channel, err := s.SaveChannel(t.Context(), Channel{Name: "Dolby", Number: "1", Kind: "iptv", Enabled: true, StreamURL: up.URL + "/channel.ts"})
	if err != nil {
		t.Fatal(err)
	}
	// The stick's tune names no Dolby decoder, so Live TV is handed none for it.
	tune := func(device string) SessionInfo {
		t.Helper()
		caps := core.ClientCaps{ClientID: device, Protocol: "plex", Product: "Plex for Roku", Platform: "Roku", VideoCodecs: []string{"h264", "hevc"}, AudioCodecs: []string{"aac", "mp3"}, HLSContainers: []string{"mpegts"}}
		if device == "stick" {
			caps.AudioLimits = []core.AudioLimit{{Codec: "aac", Name: "audio.channels", Type: "upperBound", Value: 2}}
		} else {
			caps.AudioCodecs = []string{"aac", "ac3", "eac3", "mp3"}
		}
		info, err := s.Tune(t.Context(), viewer, channel.ID, caps)
		if err != nil {
			t.Fatal(err)
		}
		return info
	}
	sound := func(info SessionInfo) string {
		for _, stream := range info.MediaInfo.Streams {
			if stream.Type == "audio" {
				return stream.Codec
			}
		}
		return ""
	}
	// played are the codecs of the first piece the viewer's list names.
	played := func(id string) []string {
		t.Helper()
		list := httptest.NewRecorder()
		s.ServePlaylist(list, httptest.NewRequestWithContext(t.Context(), "GET", "/", nil), id, viewer)
		var piece string
		for line := range strings.SplitSeq(list.Body.String(), "\n") {
			if strings.Contains(line, "/relay/") {
				piece = line
				break
			}
		}
		name, _, _ := strings.Cut(piece[strings.LastIndexByte(piece, '/')+1:], ".")
		n, err := strconv.Atoi(name)
		if list.Code != http.StatusOK || err != nil {
			t.Fatalf("playlist %d %.300s", list.Code, list.Body.String())
		}
		w := httptest.NewRecorder()
		s.ServeRelaySegment(w, httptest.NewRequestWithContext(t.Context(), "GET", "/", nil), id, n, viewer)
		file := filepath.Join(t.TempDir(), "piece.ts")
		if w.Code != http.StatusOK {
			t.Fatalf("piece %d: %d", n, w.Code)
		}
		if err := os.WriteFile(file, w.Body.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := exec.CommandContext(t.Context(), fp, "-v", "error", "-show_entries", "stream=codec_name", "-of", "default=nw=1:nk=1", file).Output()
		if err != nil {
			t.Fatal(err)
		}
		codecs := strings.Fields(string(out))
		slices.Sort(codecs)
		return slices.Compact(codecs)
	}

	first, second := tune(devices[0]), tune(devices[1])
	stick, television := first, second
	if devices[0] != "stick" {
		stick, television = second, first
	}
	later := tune("receiver")
	if sound(stick) != "aac" || stick.MediaInfo.Video().Codec != "h264" || sound(television) != "ac3" || sound(later) != "ac3" {
		t.Fatal("tuned to", sound(stick), sound(television), sound(later))
	}
	if got := played(stick.ID); !slices.Equal(got, []string{"aac", "h264"}) {
		t.Fatal("the player without Dolby is sent", got)
	}
	for name, id := range map[string]string{"beside": television.ID, "later": later.ID} {
		if got := played(id); !slices.Equal(got, []string{"ac3", "h264"}) {
			t.Error("the player with Dolby that watches", name, "is sent", got)
		}
	}
	// Where the source later sends Dolby anew, it is converted for the stick still.
	s.mu.Lock()
	ss := s.sessions[stick.ID]
	s.mu.Unlock()
	ss.mu.Lock()
	producer := ss.owned.relay
	ss.mu.Unlock()
	if _, dec := producer.reopenPlan(mediaFormat{known: true, video: "h264", audio: []audioFormat{{codec: "ac3", channels: 6, rate: 48000}}}); dec.AudioCopy || dec.AudioCodec != "aac" || dec.AudioChannels != 2 || !dec.VideoCopy {
		t.Errorf("after the source changed: %+v", dec)
	}
	if n := connections.Load(); n != 1 {
		t.Fatal("connections to the provider:", n)
	}
}
