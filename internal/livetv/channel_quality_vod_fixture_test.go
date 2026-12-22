package livetv

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// This fixture drives actual FFmpeg through the channel registry and the VOD
// admission path. The Vela harness separately verifies HTTP and physical PIDs.
func TestChannelQualityRealForcedVODAtCapacity(t *testing.T) {
	dir := os.Getenv("ETHER_CHANNEL_NEXT_FIXTURES")
	if testing.Short() || dir == "" || os.Getenv("ETHER_CHANNEL_VOD_GATE") != "1" {
		t.Skip("set ETHER_CHANNEL_VOD_GATE=1 and ETHER_CHANNEL_NEXT_FIXTURES to the next-programme media directory")
	}
	input := filepath.Join(dir, "Channel.Quality.Aurora.2026.720p.WEB-DL.H264.mkv")
	wantChannelSlots := 3
	if os.Getenv("ETHER_CHANNEL_CPU_BASELINE_SHARE") == "1" {
		wantChannelSlots = 2
	}
	type capacityCase struct {
		name                          string
		order                         []int
		limit, height, kbps, occupied int
		refuseMovie                   bool
	}
	var cases []capacityCase
	for _, order := range [][]int{{0, 2500, 2000, 3000}, {3000, 2500, 2000, 0}} {
		if os.Getenv("ETHER_CHANNEL_CPU_720_BASELINE") == "1" {
			for _, limit := range []int{2, 3} {
				name := fmt.Sprintf("cpu-720-slots-%d-first-%d", limit, order[0])
				cases = append(cases, capacityCase{name, order, limit, 720, 5000, 2, limit == 2})
			}
		} else {
			name := fmt.Sprintf("first-%d", order[0])
			cases = append(cases, capacityCase{name, order, 3, 1080, 8000, wantChannelSlots, false})
		}
	}
	if os.Getenv("ETHER_CHANNEL_CPU_720_BASELINE") == "1" {
		for _, order := range [][]int{{0, 4000}, {4000, 0}} {
			name := fmt.Sprintf("cpu-720-plex-caps-first-%d", order[0])
			cases = append(cases, capacityCase{name, order, 2, 720, 5000, 1, false})
		}
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newStagedChannel(t)
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			limit := tc.limit
			m, err := transcode.New(config.Transcode{TempDir: t.TempDir(), HWAccel: "none", MaxTranscodes: limit}, slog.New(slog.DiscardHandler), transcode.WithoutHWDetection())
			if err != nil {
				t.Fatal(err)
			}
			defer m.Close()
			info, err := m.Probe(ctx, input)
			if err != nil {
				t.Fatal(err)
			}
			format := transcode.RawFormat{Width: tc.height * 16 / 9, Height: tc.height, FPSNum: 30, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "yuv420p"}
			plan := broadcastPlan{id: "programme", policy: h.tag, open: func(ctx context.Context) (transcode.Decoder, func(), error) {
				decoder, err := m.StartDecoder(ctx, transcode.DecoderRequest{InputURL: input, Format: format, Loop: true})
				return decoder, func() {}, err
			}}
			b, err := newBroadcast(ctx, m, broadcastFakePlanner{plan: plan, screenPlan: plan}, format)
			if err != nil {
				t.Fatal(err)
			}
			b.segment = time.Second
			b.picture = libraryPicture{height: tc.height, kbps: tc.kbps}
			b.ladder = b.picture.ladder()
			reg := broadcastRegistry{}
			defer reg.close()
			tune := func(cap int) (*session, error) {
				caps := fmp4Caps
				caps.MaxBitrateKbps = cap
				if cap == 4000 {
					caps.Protocol, caps.MaxHeight = "plex", 720
				}
				step := b.ladder.step(caps)
				id := fmt.Sprintf("viewer-%d", cap)
				renditionID := fmt.Sprintf("%d-%d", step.height, step.kbps)
				lease, err := reg.acquire(ctx, broadcastKey{channelID: h.c.ID}, renditionID,
					core.Decision{Kind: core.DecisionTranscode, VideoCodec: "h264", AudioCodec: "aac", MaxHeight: step.height, BitrateKbps: step.kbps, AudioChannels: 2, AudioSampleRate: 48000},
					func() (*broadcast, error) { return b, nil }, caps)
				if err != nil {
					return nil, fmt.Errorf("cap %d: %w", cap, err)
				}
				return &session{ctx: ctx, user: core.User{ID: 1, IsOwner: true}, caps: caps, ready: true,
					info: SessionInfo{ID: id, UserID: 1, Channel: h.c}, broadcast: lease}, nil
			}
			waitForMedia := func(ss *session) error {
				lease := ss.broadcast
				lease.mu.Lock()
				b.mu.Lock()
				index := lease.attached.encoder.Segments()
				b.mu.Unlock()
				lease.mu.Unlock()
				_, err := index.Wait(ctx, -1)
				return err
			}
			type joined struct {
				viewer *session
				err    error
			}
			var viewers []*session
			groups := [][]int{tc.order[:1], tc.order[1:]}
			if len(tc.order) == 4 {
				groups = [][]int{tc.order[:1], tc.order[1:3], tc.order[3:]}
			}
			for _, group := range groups {
				done := make(chan joined, len(group))
				for _, cap := range group {
					go func() {
						ss, err := tune(cap)
						done <- joined{ss, err}
					}()
				}
				for range group {
					result := <-done
					if result.err != nil {
						t.Error(result.err)
						continue
					}
					ss := result.viewer
					defer ss.broadcast.close()
					defer ss.delivery.close()
					if err := waitForMedia(ss); err != nil {
						t.Errorf("cap %d first media: %v", ss.caps.MaxBitrateKbps, err)
					}
					viewers = append(viewers, ss)
				}
				if t.Failed() {
					return
				}
			}
			if got := m.EncodingCount(); got != tc.occupied {
				t.Fatalf("the channel viewers charge %d slots, want %d before forcing VOD", got, tc.occupied)
			}
			if tc.height == 720 {
				outputs := make(map[int]*broadcastRendition, len(viewers))
				for _, ss := range viewers {
					lease := ss.broadcast
					lease.mu.Lock()
					outputs[ss.caps.MaxBitrateKbps] = lease.attached
					lease.mu.Unlock()
				}
				if len(tc.order) == 2 {
					if outputs[0] == nil || outputs[0] != outputs[4000] {
						t.Fatal("the Plex-capped viewer does not share the full 720p encoder")
					}
				} else if outputs[0] == nil || outputs[0] != outputs[3000] || outputs[2000] == nil ||
					outputs[2000] != outputs[2500] || outputs[0] == outputs[2000] {
					t.Fatal("the four viewers did not share the two expected 720p outputs")
				}
			}
			tuneTime := time.Now()
			vod, err := m.StartHLS(ctx, core.HLSRequest{SessionID: "forced-vod", InputURL: input, Info: *info, WaitForEncoder: true,
				Decision: core.Decision{Kind: core.DecisionTranscode,
					VideoCodec: "h264", AudioCodec: "aac", MaxHeight: 480, BitrateKbps: 1000}})
			if tc.refuseMovie {
				if !errors.Is(err, transcode.ErrTooManyTranscodes) {
					t.Errorf("expected beta 9 capacity refusal with two occupied slots, got %v", err)
				}
				if vod != nil {
					defer m.Stop(vod.ID())
				}
			} else if err != nil {
				if errors.Is(err, transcode.ErrTooManyTranscodes) {
					t.Errorf("forced VOD refused after %s with %d active slots: %v", time.Since(tuneTime).Round(time.Millisecond), m.EncodingCount(), err)
				} else {
					t.Errorf("forced VOD start: %v", err)
				}
			} else {
				defer m.Stop(vod.ID())
				playlist := httptest.NewRecorder()
				vod.ServePlaylist(playlist, httptest.NewRequest(http.MethodGet, "/index.m3u8", nil).WithContext(ctx))
				var name string
				segment := -1
				for line := range strings.SplitSeq(playlist.Body.String(), "\n") {
					if n, ok := transcode.ParseSegmentName(strings.TrimSpace(line)); ok && n >= 0 {
						name, segment = strings.TrimSpace(line), n
						break
					}
				}
				if playlist.Code != http.StatusOK || segment < 0 {
					t.Fatalf("forced VOD playlist admitted no media: HTTP %d", playlist.Code)
				}
				media := httptest.NewRecorder()
				vod.ServeSegment(media, httptest.NewRequest(http.MethodGet, "/"+strings.TrimLeft(name, "/"), nil).WithContext(ctx), segment)
				if media.Code != http.StatusOK || media.Body.Len() == 0 {
					t.Errorf("forced VOD did not publish encoded media: status %d after %s (%d bytes)", media.Code, time.Since(tuneTime).Round(time.Millisecond), media.Body.Len())
				}
			}
			for _, ss := range viewers {
				media := httptest.NewRecorder()
				h.s.serveBroadcastPlaylist(media, httptest.NewRequest(http.MethodGet, "/index.m3u8", nil), ss)
				if media.Code != http.StatusOK || media.Body.Len() == 0 {
					t.Errorf("cap %d did not continue after the VOD request: %d", ss.caps.MaxBitrateKbps, media.Code)
				}
			}
			if got := m.EncodingCount(); got > limit {
				t.Errorf("VOD and the remaining channels charged %d slots with limit %d", got, limit)
			}
		})
	}
}
