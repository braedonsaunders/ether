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
	b.observeStartupVideoFailure(ctx, s, explicit, false)
}

func (b *Broker) observeStartupVideoFailure(ctx context.Context, s *brokerSession, explicit, stalled bool) {
	if s.live || s.discAuthored || s.queued || s.outgoing || s.caps.NoPlaybackTelemetry ||
		(s.public.Protocol == "vela" && s.confirmedPlayback) ||
		!startupRecoverySurface(s.public.Protocol) {
		return
	}
	ps, ok := b.deps.Playback.Session(s.playID)
	if !ok || ps == nil || (ps.Experience != nil && ps.Experience.Pictured && (!stalled || ps.Watched > 0)) {
		return
	}
	if !explicit && (ps.Experience == nil || !ps.Experience.Requested || (ps.ViewOffset == nil && ps.BytesServed == 0)) {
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
	var rejected core.Decision
	var decisionErr error
	for _, height := range []int{0, 2160, 1440, 1080, 720, 576, 480, 360, 240, 144} {
		attempt := req
		attempt.Intent.Options.MaxHeight = stricterLimit(req.Intent.Options.MaxHeight, height)
		d, err := b.decideProfileOutput(ps, attempt)
		if err != nil {
			decisionErr = err
			continue
		}
		rejected = d
		if d.Kind != core.DecisionTranscode || d.VideoCopy || d.VideoCodec != "h264" {
			continue
		}
		if d, ok := constrainedH264(d, ps.Info, attempt.Caps, true); ok {
			d.StartupAVC = true
			return d, nil
		}
	}
	if decisionErr != nil && rejected.Kind == "" {
		return core.Decision{}, decisionErr
	}
	return core.Decision{}, &frontend.NoCompatiblePathError{RejectedPaths: []frontend.RejectedPlaybackPath{
		{Path: "video", Reasons: []string{outputRejection(rejected, ps.Info, req.Intent.AllowTranscoding)}},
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

// Some clients ask for the next delivery mode before stopping the first
// binding. Match the old attempt under the owner gate and treat a narrower
// delivery request as retry evidence even if its failed-stop is still in flight.
func (b *Broker) noteClientStartupRetry(ctx context.Context, req frontend.PlanRequest, ps *core.PlaySession, previousID string) {
	if !startupRecoverySurface(req.Protocol) || req.Intent.Estimate || req.Caps.StaticRead ||
		req.Intent.Queued || req.Viewer == nil || req.Item == 0 || ps.Info.Video() == nil {
		return
	}
	var previous *brokerSession
	revision := sourceRevision(ps)
	b.mu.Lock()
	for id, s := range b.sessions {
		if (previousID != "" && id != previousID) || s.public.ViewerID != req.Viewer.ID ||
			s.public.Protocol != req.Protocol || s.public.Device.ID != req.Device.ID ||
			s.public.Item != req.Item || s.outgoing || s.queued ||
			(s.playID != ps.ID && (s.sourceETag == "" || s.sourceETag != revision)) {
			continue
		}
		opts := req.Intent.Options
		if !(s.opts.DirectPlay && !opts.DirectPlay || s.opts.DirectStream && !opts.DirectStream ||
			opts.MaxHeight > 0 && (s.opts.MaxHeight == 0 || opts.MaxHeight < s.opts.MaxHeight) ||
			opts.MaxBitrateKbps > 0 && s.opts.MaxBitrateKbps > opts.MaxBitrateKbps) {
			continue
		}
		if previous != nil {
			previous = nil
			break
		}
		snapshot := *s
		previous = &snapshot
	}
	b.mu.Unlock()
	if previous != nil {
		b.noteStartupVideoFailure(ctx, previous, false)
	}
}
