package livetv

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// tornProvider sends a channel as it is recorded, four seconds ahead. From the fourth
// second on six packets of the picture are missing once a second, behind the full pictures.
func tornProvider(t *testing.T, args ...string) (*httptest.Server, *providerLines) {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	const seconds, sound = 60, 4
	whole, err := exec.CommandContext(t.Context(), ffmpeg, append(append([]string{"-hide_banner", "-v", "error",
		"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=25,noise=alls=12:allf=t", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000", "-t", "60"}, args...),
		"-pix_fmt", "yuv420p", "-c:a", "aac", "-b:a", "96k", "-ac", "2", "-muxrate", "4M", "-f", "mpegts", "pipe:1")...).Output()
	if err != nil {
		t.Skipf("this ffmpeg can't make the stream: %v", err)
	}
	var out []byte
	at := make([]int, seconds+1) // where each second begins
	packets, left := len(whole)/tsPacket, 0
	for i := range packets {
		if i%(packets/seconds) == 0 && i*seconds/packets < len(at) {
			at[i*seconds/packets] = len(out)
		}
		if i*seconds/packets >= sound && i%(packets/seconds) == packets/seconds*6/10 {
			left = 6
		}
		packet := whole[i*tsPacket : (i+1)*tsPacket]
		if int(packet[1]&0x1f)<<8|int(packet[2]) == 0x100 && left > 0 {
			left--
			continue
		}
		out = append(out, packet...)
	}
	at[seconds] = len(out)
	lines := new(providerLines)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lines.Add(1)
		w.Header().Set("Content-Type", "video/mp2t")
		_, _ = w.Write(out[:at[4]])
		w.(http.Flusher).Flush()
		for i := 4; i < seconds; i++ {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(time.Second):
			}
			_, _ = w.Write(out[at[i]:at[i+1]])
			w.(http.Flusher).Flush()
		}
		<-r.Context().Done()
	}))
	t.Cleanup(func() { up.CloseClientConnections(); up.Close() })
	return up, lines
}

// A channel whose picture is damaged for good begins as a copy and changes to the encoder
// while it runs, for a viewer of MP4 pieces as well, at the second and third start as at
// the first. Where no encoder is free, the copy
// plays on undisturbed, over the same line.
func TestATornChannelIsConvertedWhileItRuns(t *testing.T) {
	hevc := []string{"-c:v", "libx265", "-preset", "ultrafast", "-x265-params", "keyint=50:min-keyint=50:scenecut=0:repeat-headers=1:log-level=none", "-b:v", "2M"}
	h264 := []string{"-c:v", "libx264", "-preset", "ultrafast", "-g", "50", "-sc_threshold", "0", "-b:v", "2M"}
	for _, tc := range []struct {
		name, container string
		codec           []string
		full            bool
	}{
		{"HEVC in MP4", "fmp4", hevc, false},
		{"H.264 in a transport stream", "mpegts", h264, false},
		{"HEVC in MP4, no encoder is free", "fmp4", hevc, true},
		{"H.264 in a transport stream, no encoder is free", "mpegts", h264, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			up, lines := tornProvider(t, tc.codec...)
			m := oneEncoder(t)
			release := func() {}
			if tc.full {
				busy, err := m.ReserveChannelEncoder(t.Context(), transcode.ChannelWork{Codec: "h264", Height: 720, FPSNum: 25, FPSDen: 1}, "")
				if err != nil {
					t.Fatal(err)
				}
				release = sync.OnceFunc(busy.Release)
				defer release()
			}
			s := testService(t, Options{HTTPClient: up.Client(), Transcoder: m})
			c, err := s.SaveChannel(t.Context(), Channel{Name: "One", Number: "1", Kind: "iptv", Enabled: true, StreamURL: up.URL + "/one.ts"})
			if err != nil {
				t.Fatal(err)
			}
			if err := normalizeStreamSources(&c); err != nil {
				t.Fatal(err)
			}
			u := &core.User{ID: 1, IsOwner: true}
			start := func() (*relayProducer, func() (bool, int), func()) {
				t.Helper()
				info, err := s.Tune(t.Context(), u, c.ID, core.ClientCaps{ClientID: "tv", Protocol: "vela", VideoCodecs: []string{"h264", "hevc"}, AudioCodecs: []string{"aac"}, HLSContainers: []string{tc.container}})
				if err != nil {
					t.Fatal(err)
				}
				ss, err := s.getSession(t.Context(), info.ID, u)
				if err != nil {
					t.Fatal(err)
				}
				ss.mu.Lock()
				lease := ss.owned
				ss.mu.Unlock()
				if lease == nil || lease.relay == nil {
					t.Fatal("the channel does not start as a copy")
				}
				p := lease.relay
				state := func() (copied bool, producers int) {
					p.mu.Lock()
					defer p.mu.Unlock()
					return p.dec.VideoCopy, p.gen
				}
				copied, _ := state()
				p.mu.Lock()
				container := p.dec.Container
				p.mu.Unlock()
				if want := map[string]string{"fmp4": transcode.ContainerFMP4, "mpegts": transcode.ContainerMPEGTS}[tc.container]; !copied || container != want {
					t.Fatalf("starts copied %t, in %s", copied, container)
				}
				return p, state, func() { s.Stop(context.Background(), info.ID, u) }
			}
			until := func(what string, done func() bool) {
				t.Helper()
				for began := time.Now(); !done(); time.Sleep(50 * time.Millisecond) {
					if time.Since(began) > 50*time.Second {
						t.Fatal(what)
					}
				}
			}
			if !tc.full {
				for i := range 3 {
					_, state, stop := start()
					began := time.Now()
					until("the broken picture is copied on", func() bool { copied, _ := state(); return !copied })
					t.Logf("start %d: converted %.1f s after the answer", i+1, time.Since(began).Seconds())
					stop()
					until("the damage is not in the history", func() bool { h, _ := s.sourceHistory(c.ID, c.StreamSources[0]); return h.DamageEvents > 0 })
				}
				return
			}
			p, state, stop := start()
			defer stop()
			opened := lines.Load()
			_, before := state()
			until("nobody tried to convert it", func() bool { _, now := state(); return now > before })
			listed := func() int64 { p.tl.mu.Lock(); defer p.tl.mu.Unlock(); return p.tl.window[len(p.tl.window)-1].seq }
			last := listed()
			until("the copy stands still", func() bool { return listed() >= last+5 })
			copied, after := state()
			if !copied || after > before+1 || lines.Load() != opened || p.tl.slateRunCount() != 0 {
				t.Fatalf("copied %t, %d producers after %d, %d lines after %d, %d reconnect screens", copied, after, before, lines.Load(), opened, p.tl.slateRunCount())
			}
			// An encoder is free again, and the two minutes are over.
			release()
			p.mu.Lock()
			escalated := p.escalated
			p.mu.Unlock()
			if escalated {
				t.Fatal("nothing else can end this copy any more")
			}
			p.mu.Lock()
			p.damageRetryAt = time.Time{}
			p.mu.Unlock()
			until("it is not converted although an encoder is free", func() bool { copied, _ := state(); return !copied })
		})
	}
}
