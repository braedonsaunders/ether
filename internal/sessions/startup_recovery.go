package sessions

import (
	"context"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/transcode"
)

func startupRecoverySurface(protocol frontend.Protocol) bool {
	return protocol == "plex" || protocol == "jellyfin" || protocol == "emby" || protocol == "vela"
}

// startupVideo describes the video the decoder received, including any resize
// on an encoded path. Direct and remux paths retain the source geometry.
func startupVideo(info core.MediaInfo, d core.Decision) (string, int) {
	v := info.Video()
	if v == nil || info.Estimated {
		return "", 0
	}
	if d.Kind == core.DecisionDirectPlay || d.VideoCopy {
		return profileName(v.Codec), v.Height
	}
	_, height := transcode.OutputGeometry(v, d.MaxHeight)
	return profileName(d.VideoCodec), height
}

func (b *Broker) noteStartupVideoFailure(ctx context.Context, s *brokerSession, explicit bool) {
	if s.live || s.discAuthored || s.queued || s.outgoing || s.caps.NoPlaybackTelemetry ||
		!startupRecoverySurface(s.public.Protocol) {
		return
	}
	ps, ok := b.deps.Playback.Session(s.playID)
	if !ok || ps == nil || (ps.Experience != nil && ps.Experience.Pictured) {
		return
	}
	if !explicit && (ps.Experience == nil || !ps.Experience.Requested || s.format == "") {
		return
	}
	d := s.decision
	if ps.DeliveryDecision != nil {
		d = *ps.DeliveryDecision
	}
	codec, height := startupVideo(ps.Info, d)
	if codec == "" || codec == "h264" || height <= 0 {
		return
	}
	b.rememberStartupVideoFailure(ctx, s, codec, height)
}

func (b *Broker) applyStartupRecovery(ctx context.Context, req *frontend.PlanRequest, info core.MediaInfo, decision core.Decision) bool {
	if req.Viewer == nil || req.Device.ID == "" || req.Item == 0 || req.Channel != "" ||
		req.Intent.Estimate || req.Caps.StaticRead || !startupRecoverySurface(req.Protocol) {
		return false
	}
	codec, height := startupVideo(info, decision)
	if codec == "" || codec == "h264" || height <= 0 {
		return false
	}
	key := deviceKey{viewer: req.Viewer.ID, protocol: req.Protocol, device: req.Device.ID}
	if failed := b.startupVideoFailures(ctx, key)[codec]; failed <= 0 || height < failed {
		return false
	}
	return b.forceStartupAVC(req)
}

func (b *Broker) forceStartupAVC(req *frontend.PlanRequest) bool {
	if b.videoOff(req.Caps) || (req.Intent.AllowTranscoding != nil && !*req.Intent.AllowTranscoding) {
		return false
	}
	c := &req.Caps
	if len(c.VideoCodecs) > 0 && !c.SupportsVideo("h264") && !slices.Contains(c.TranscodeVideoCodecs, "h264") {
		return false
	}
	c.StartupAVC = true
	c.VideoCodecs = []string{"h264"}
	c.TranscodeVideoCodecs = []string{"h264"}
	c.HDR10, c.DolbyVision, c.DolbyVisionBaseOnly = false, false, false
	c.HDRFormats, c.DVProfiles, c.DVProfileVariants = nil, nil, nil
	c.AlwaysEncodeVideo = true
	req.Intent.Options.DirectPlay, req.Intent.Options.DirectStream = false, false
	req.Intent.Options.DisableVideoTranscode = true // Suppress optional enhancement.
	return true
}

// decideStartupAVC retains profile constraints and lowers the output height
// when required by the declared H.264 level or delivery profile.
func (b *Broker) decideStartupAVC(ps *core.PlaySession, req frontend.PlanRequest) (core.Decision, error) {
	for _, height := range []int{0, 2160, 1440, 1080, 720, 576, 480, 360, 240, 144} {
		attempt := req
		attempt.Intent.Options.MaxHeight = stricterLimit(req.Intent.Options.MaxHeight, height)
		d, err := b.decideProfileOutput(ps, attempt)
		if err != nil || d.Kind != core.DecisionTranscode || d.VideoCopy || d.VideoCodec != "h264" {
			continue
		}
		if d, ok := constrainedH264(d, ps.Info, attempt.Caps, b.h264EncoderVerified()); ok {
			d.StartupAVC = true
			return d, nil
		}
	}
	return core.Decision{}, &frontend.NoCompatiblePathError{RejectedPaths: []frontend.RejectedPlaybackPath{
		{Path: "video", Reasons: []string{"No compatible H.264 output"}},
	}}
}

func (b *Broker) startupAdmission(ctx context.Context) func(*core.PlaySession, *frontend.PlanRequest) (core.Decision, error) {
	return func(ps *core.PlaySession, req *frontend.PlanRequest) (core.Decision, error) {
		candidate := *req
		if !req.Caps.StartupAVC {
			b.applyStartupRecovery(ctx, &candidate, ps.Info, core.Decision{Kind: core.DecisionDirectPlay})
		}
		d, err := b.admitPlanDecision(ps, &candidate)
		if err == nil && !candidate.Caps.StartupAVC && b.applyStartupRecovery(ctx, &candidate, ps.Info, d) {
			d, err = b.admitPlanDecision(ps, &candidate)
		}
		*req = candidate
		return d, err
	}
}
