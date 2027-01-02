package livetv

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

type tvPictureEncoder struct {
	compatibilityTranscoder
	busy     bool
	attempts int
}

func (tc *tvPictureEncoder) StartHLS(ctx context.Context, req core.HLSRequest) (core.HLSSession, error) {
	if req.Decision.EncodesVideo(req.Info) {
		tc.attempts++
		if tc.busy {
			return nil, transcode.ErrTooManyTranscodes
		}
	}
	return tc.fakeTranscoder.StartHLS(ctx, req)
}

func TestTVRelayPictureChange(t *testing.T) {
	for _, mode := range []string{"available", "busy", "forbidden", "phone"} {
		t.Run(mode, func(t *testing.T) {
			tc := &tvPictureEncoder{busy: mode == "busy"}
			caps := plexTV
			caps.VideoCodecs = []string{"h264", "hevc"}
			caps.AudioCodecs = []string{"ac3", "aac"}
			caps.HLSContainers = []string{"mpegts"}
			caps.NoVideoTranscode = mode == "forbidden"
			if mode == "phone" {
				caps.Product, caps.Platform = "Plex for iOS", "iOS"
			}
			ss := &session{ctx: t.Context(), caps: caps, copyFirst: true}
			s := &Service{ctx: t.Context(), o: Options{Transcoder: tc, Now: time.Now, Logger: slog.New(slog.DiscardHandler)}}
			s.inputRelay.bySess = map[*session]*inputGrant{ss: {ctx: t.Context(), resources: map[string]*relayResource{"0": {name: "input.ts"}}}}
			p := s.newRelayProducer(ss, core.MediaInfo{}, caps, core.Decision{Container: "mpegts", VideoCopy: true}, 2*time.Second)
			defer p.close()
			var opening relayOutputKey
			for i, codec := range []string{"h264", "hevc", "h264"} {
				info := core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{
					{Type: "video", Codec: codec, Width: 1920, Height: 1080},
					{Type: "audio", Index: 1, Codec: "ac3", Channels: 6, SampleRate: 48000},
				}}
				d, cut, _ := s.relayPlan(ss, info)
				if !d.VideoCopy {
					t.Fatalf("unexpected source decision for %s", codec)
				}
				if i == 0 {
					opening = outputKey(ss, caps, d, cut)
				} else if i == 1 && outputKey(ss, caps, d, cut) == opening {
					t.Fatal("a fresh HEVC tune could reuse the earlier H.264 list")
				}
				if err := p.start(t.Context(), info, d, cut, false, true); err != nil {
					t.Fatal(err)
				}
				want, copyVideo := codec, true
				if i == 1 && mode == "available" {
					want, copyVideo = "h264", false
				}
				got := p.dec
				if got.VideoCopy != copyVideo || got.VideoCodec != want || !got.AudioCopy || got.Container != "mpegts" {
					t.Errorf("step %d got %s copy=%t audio copy=%t, want %s copy=%t", i, got.VideoCodec, got.VideoCopy, got.AudioCopy, want, copyVideo)
				}
				p.tl.format = mediaFormat{known: true, video: got.VideoCodec, audio: []audioFormat{{codec: "ac3", channels: 6, rate: 48000}}}
			}
			if (tc.attempts != 0) != (mode == "available" || mode == "busy") {
				t.Fatalf("encoder attempts %d", tc.attempts)
			}
		})
	}
}

func TestTVRelayPictureLimits(t *testing.T) {
	caps := plexTV
	caps.VideoCodecs, caps.MaxHeight, caps.HDR10 = []string{"h264", "hevc"}, 720, true
	tl := &ownedTimeline{hint: slateProfile{container: "ts"}, format: mediaFormat{video: "h264"}}
	p := &relayProducer{caps: caps, tl: tl, s: &Service{o: Options{Transcoder: &vaapiRelayTranscoder{}}}}
	info := core.MediaInfo{Streams: []core.StreamInfo{
		{Type: "video", Codec: "hevc", Width: 1920, Height: 1080, BitDepth: 10, ColorTransfer: "smpte2084"},
	}}
	copyVideo := core.Decision{VideoCopy: true, Container: "mpegts"}
	if d := p.keepPicture(info, copyVideo); d.VideoCopy || d.VideoCodec != "h264" || !d.ToneMap || d.MaxHeight > 720 || d.MaxHeight <= 0 {
		t.Fatalf("HDR backup on an SDR programme: %+v", d)
	}
	tl.format.video = "hevc"
	info.Video().Codec, info.Video().ColorTransfer, info.Video().BitDepth = "h264", "bt709", 8
	if d := p.keepPicture(info, copyVideo); d.VideoCopy || d.VideoCodec != "hevc" {
		t.Fatalf("HEVC encoder available: %+v", d)
	}
	p.s.o.Transcoder = &compatibilityTranscoder{}
	if d := p.keepPicture(info, copyVideo); !d.VideoCopy {
		t.Fatal("forced HEVC without an encoder")
	}
}
