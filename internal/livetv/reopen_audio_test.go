package livetv

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

type cacheReturnTC struct {
	compatibilityTranscoder
	ac3   atomic.Bool
	calls atomic.Int32
}

func (tc *cacheReturnTC) Probe(_ context.Context, _ string) (*core.MediaInfo, error) {
	tc.calls.Add(1)
	info := tc.info
	info.Streams = append([]core.StreamInfo(nil), info.Streams...)
	if tc.ac3.Load() {
		info.Streams[1].Codec = "ac3"
	}
	return &info, nil
}
func TestOpenAgainAfterSoundChanged(t *testing.T) {
	for _, name := range []string{"mpegts", "hls", "hls between viewings", "hls refused backup", "hls copy first refused backup"} {
		t.Run(name, func(t *testing.T) {
			kind := name
			between := name == "hls between viewings"
			copyFirst := name == "hls copy first refused backup"
			backup := copyFirst || name == "hls refused backup"
			if between || backup {
				kind = "hls"
			}
			tc := &cacheReturnTC{}
			tc.info = core.MediaInfo{Container: kind, Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 1280, Height: 720}, {Index: 1, Type: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Default: true}}}
			var down atomic.Bool
			var refused, backupFirst atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if down.Load() {
					if n := refused.Add(1); r.URL.Path == "/backup" {
						backupFirst.CompareAndSwap(0, n)
					}
					w.WriteHeader(503)
					return
				}
				if kind == "hls" && r.URL.Path != "/part.ts" {
					w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
					fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\npart.ts\n")
					return
				}
				w.Header().Set("Content-Type", "video/mp2t")
				g := &tsGen{cc: map[int]byte{}, gop: 25, dts: 90000, ac3: tc.ac3.Load()}
				for range 100 {
					frame := g.next()
					if g.ac3 {
						frame = append(frame[:len(frame)-2*tsPacket], g.pkt(0x101, true, nil, append(pesHeader(0xbd, g.dts, g.dts), 0x0b, 0x77, 0, 0, 0, 0x40, 0x40, 0))...)
					}
					w.Write(frame)
				}
				w.(http.Flusher).Flush()
				if kind == "mpegts" {
					<-r.Context().Done()
				}
			}))
			defer up.Close()
			s := testService(t, Options{HTTPClient: up.Client(), Transcoder: tc})
			defer s.Close()
			ctx := t.Context()
			channel := Channel{Number: "1", Name: "Fixture", Kind: "iptv", Enabled: true, StreamURL: up.URL + "/live"}
			if copyFirst {
				channel.PlaybackMode = PlaybackCopyFirst
			}
			ch, err := s.SaveChannel(ctx, channel)
			if err != nil {
				t.Fatal(err)
			}
			viewer := &core.User{ID: 1}
			caps := core.ClientCaps{Protocol: "jellyfin", ClientID: "box", Platform: "Android TV", Product: "Jellyfin for Android TV", VideoCodecs: []string{"h264", "hevc"}, AudioCodecs: []string{"aac", "mp3"}, HLSContainers: []string{"fmp4"}}
			ch, err = s.Channel(ctx, ch.ID)
			if err != nil {
				t.Fatal(err)
			}
			if between {
				first, err := s.Tune(ctx, viewer, ch.ID, caps)
				if err != nil {
					t.Fatal(err)
				}
				if err := s.Stop(ctx, first.ID, viewer); err != nil {
					t.Fatal(err)
				}
				tc.ac3.Store(true)
			}
			src := s.orderedSourceCandidates(ch)[0]
			if backup {
				ch.StreamSources = []StreamSource{src, {ID: "backup", URL: up.URL + "/backup", Enabled: true}}
			}
			ss := &session{ctx: ctx, ephemeral: backup, copyFirst: copyFirst, info: SessionInfo{ID: "before", Channel: ch}, caps: caps, inputSource: src, inputURL: src.URL}
			raw, _, headers, err := s.resolveSessionSource(ctx, ss, ch, &src)
			if err != nil {
				t.Fatal(err)
			}
			ss.inputURL, ss.inputHeaders = raw, headers
			src.URL = raw
			ss.inputSource = src
			if err := s.grantDirectInput(ss, src, headers); err != nil {
				t.Fatal(err)
			}
			if _, err := s.paceSessionInput(ctx, ss); err != nil {
				t.Fatal(err)
			}
			if _, _, err := s.sniffInput(ctx, ss, 7); err != nil {
				t.Fatal(err)
			}
			initial, err := s.probeSessionInput(ctx, ss)
			if err != nil {
				t.Fatal(err)
			}
			g := s.sessionGrant(ss)
			if g == nil || (g.copyInput != nil) != copyFirst {
				t.Fatal("unexpected grant mode")
			}
			key := grantProbeKey(ss, g)
			s.probeMu.Lock()
			_, cached := s.probeCache[key]
			s.storeProbeLocked("unrelated", *initial)
			s.probeMu.Unlock()
			if !cached {
				t.Fatal("missing original probe")
			}
			ss.info.MediaInfo = initial
			s.rememberTuneFacts(ss)
			dec, cut, _ := s.relayPlan(ss, *initial)
			p := s.newRelayProducer(ss, *initial, relayCaps(caps), dec, cut)
			if between {
				// The first viewing was healthy. The next launch reuses the old
				// probe and its AAC filter fails on the new AC-3 program.
				if initial.Streams[1].Codec != "aac" || !dec.AudioCopy {
					t.Fatal("expected cached AAC copy")
				}
				if err := p.start(ctx, *initial, dec, cut, false, false); err != nil {
					t.Fatal(err)
				}
				p.recover(ctx, "relay ended")
			} else {
				down.Store(true)
				s.noteSourceEvidence(ch.ID, src, SourceEvidence{Stalls: 1})
				p.recover(ctx, "input failed")
				if refused.Load() == 0 {
					t.Fatal("no refusal")
				}
			}
			if backup && (backupFirst.Load() != 1 || refused.Load() < 2) {
				t.Fatalf("backup request=%d refusals=%d", backupFirst.Load(), refused.Load())
			}
			s.probeMu.Lock()
			_, stale := s.probeCache[key]
			_, kept := s.probeCache["unrelated"]
			s.probeMu.Unlock()
			if stale || !kept {
				t.Errorf("departing cached=%v unrelated kept=%v", stale, kept)
			}
			p.close()
			s.revokeInput(ss)
			tc.ac3.Store(true)
			down.Store(false)
			second, err := s.Tune(ctx, viewer, ch.ID, caps)
			if err != nil {
				t.Fatal("reopen", err)
			}
			defer s.Stop(ctx, second.ID, viewer)
			if len(tc.requests) < 1 || tc.calls.Load() < 2 {
				t.Fatalf("launches=%d probes=%d", len(tc.requests), tc.calls.Load())
			}
			last := tc.requests[len(tc.requests)-1]
			t.Logf("reopen probes=%d launches=%d audio=%s copy=%v", tc.calls.Load(), len(tc.requests), last.Info.Streams[1].Codec, last.Decision.AudioCopy)
			if last.Info.Streams[1].Codec != "ac3" || last.Decision.AudioCopy {
				t.Error("stale audio on second press")
			}
		})
	}
}
