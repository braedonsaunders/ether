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
	for _, order := range [][]int{{0, 2500, 2000, 3000}, {3000, 2500, 2000, 0}} {
		t.Run(fmt.Sprintf("first-%d", order[0]), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			const limit = 3
			m, err := transcode.New(config.Transcode{TempDir: t.TempDir(), HWAccel: "none", MaxTranscodes: limit}, slog.New(slog.DiscardHandler), transcode.WithoutHWDetection())
			if err != nil {
				t.Fatal(err)
			}
			defer m.Close()
			info, err := m.Probe(ctx, input)
			if err != nil {
				t.Fatal(err)
			}
			h := newStagedChannel(t)
			format := transcode.RawFormat{Width: 1920, Height: 1080, FPSNum: 30, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "yuv420p"}
			plan := broadcastPlan{id: "programme", policy: h.tag, open: func(ctx context.Context) (transcode.Decoder, func(), error) {
				decoder, err := m.StartDecoder(ctx, transcode.DecoderRequest{InputURL: input, Format: format, Loop: true})
				return decoder, func() {}, err
			}}
			b, err := newBroadcast(ctx, m, broadcastFakePlanner{plan: plan, screenPlan: plan}, format)
			if err != nil {
				t.Fatal(err)
			}
			b.segment = time.Second
			b.picture = libraryPicture{height: 1080, kbps: 8000}
			b.ladder = b.picture.ladder()
			reg := broadcastRegistry{}
			defer reg.close()
			tune := func(cap int) (*session, error) {
				caps := fmp4Caps
				caps.MaxBitrateKbps = cap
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
			for _, group := range [][]int{order[:1], order[1:3], order[3:]} {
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
			if got := m.EncodingCount(); got != wantChannelSlots {
				t.Fatalf("the four viewers charge %d slots, want %d before forcing VOD", got, wantChannelSlots)
			}
			tuneTime := time.Now()
			vod, err := m.StartHLS(ctx, core.HLSRequest{SessionID: "forced-vod", InputURL: input, Info: *info, WaitForEncoder: true,
				Decision: core.Decision{Kind: core.DecisionTranscode,
					VideoCodec: "h264", AudioCodec: "aac", MaxHeight: 480, BitrateKbps: 1000}})
			if err != nil {
				if errors.Is(err, transcode.ErrTooManyTranscodes) {
					t.Errorf("forced VOD refused after %s with %d active slots: %v", time.Since(tuneTime).Round(time.Millisecond), m.EncodingCount(), err)
				} else {
					t.Errorf("forced VOD start: %v", err)
				}
			} else {
				defer m.Stop(vod.ID())
				media := httptest.NewRecorder()
				vod.ServeSegment(media, httptest.NewRequest(http.MethodGet, "/0.ts", nil).WithContext(ctx), 0)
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
