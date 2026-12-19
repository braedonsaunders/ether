package sessions

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/transcode"
)

type velaDeliveryKey struct {
	viewer                   int64
	device, address, network string
}

type velaDeliveryLimit struct {
	kbps int
	at   time.Time
}

const velaDeliveryLifetime = 90 * time.Second

func (b *Broker) velaOpeningPolicy(s *brokerSession, ps *core.PlaySession, hint *frontend.VelaABRHint) *core.VelaOpeningPolicy {
	key := velaDeliveryKey{s.public.ViewerID, s.clientID, s.caps.ClientIP, hint.NetworkClass}
	policy := &core.VelaOpeningPolicy{EpisodeOffset: ps.SegmentStart}
	now := b.deps.Now()
	if !s.caps.NoPlaybackTelemetry && key.device != "" && key.address != "" {
		b.mu.Lock()
		last := b.velaDelivery[key]
		b.mu.Unlock()
		if now.Sub(last.at) < velaDeliveryLifetime {
			policy.RouteKbps = last.kbps
		}
		policy.ObserveDelivery = func(kbps int) { b.noteVelaDelivery(key, kbps) }
	}
	policy.SustainableKbps = hint.SustainableBitrateKbps
	clientHistory := hint.EstimateSource == "history" && hint.SustainableBitrateKbps > 0
	policy.Uncertain = !clientHistory || policy.RouteKbps <= 0
	if !clientHistory && policy.RouteKbps <= 0 {
		policy.SeedHeight = 1080
		if hint.NetworkClass == "metered" {
			policy.SeedHeight = 720
		}
	}
	if meter, ok := b.deps.Playback.(interface{ RecentSourceRouteKbps(*core.PlaySession) int }); ok {
		policy.SourceRouteKbps = meter.RecentSourceRouteKbps(ps)
		policy.RouteKbps = stricterLimit(policy.RouteKbps, policy.SourceRouteKbps)
	}
	return policy
}

// VelaDirectOpeningFits checks the progressive file against the same delivery
// budgets used by HLS. A viewport is only an encode selection hint.
func (b *Broker) VelaDirectOpeningFits(ctx context.Context, access frontend.SessionAccess, id string, hint *frontend.VelaABRHint) bool {
	s, _, err := b.access(ctx, access, id)
	if err != nil {
		return false
	}
	ps, ok := b.deps.Playback.Session(s.playID)
	if !ok || ps == nil {
		return false
	}
	video := ps.Info.Video()
	if video == nil {
		return false
	}
	if hint == nil {
		hint = &frontend.VelaABRHint{NetworkClass: "unmetered"}
	}
	policy := b.velaOpeningPolicy(s, ps, hint)
	if s.caps.Remote && policy.SeedHeight > 0 && core.ResolutionTier(video.Width, video.Height) == 2160 {
		return false
	}
	// Match the LAN copy policy. With no client hint, use a measured route
	// if available and otherwise keep the client's ordinary transport choice.
	if hint.EstimateSource == "" || !s.caps.Remote && hint.NetworkClass != "metered" {
		if policy.RouteKbps == 0 && policy.SustainableKbps == 0 {
			return true
		}
		policy.Uncertain = false
	}
	peak := transcode.HLSCopyPeakKbps(ps.Info, 0)
	return !policy.Uncertain && peak > 0 && policy.Fits(peak)
}

func (b *Broker) noteVelaDelivery(key velaDeliveryKey, kbps int) {
	now := b.deps.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.velaDelivery == nil {
		b.velaDelivery = make(map[velaDeliveryKey]velaDeliveryLimit)
	}
	last, exists := b.velaDelivery[key]
	if !exists && len(b.velaDelivery) >= 1024 {
		for k, value := range b.velaDelivery {
			if now.Sub(value.at) >= velaDeliveryLifetime {
				delete(b.velaDelivery, k)
			}
		}
		if len(b.velaDelivery) >= 1024 {
			return
		}
	}
	// React to lower capacity immediately. Recover gradually as reads improve.
	if now.Sub(last.at) < velaDeliveryLifetime && kbps > last.kbps {
		kbps = last.kbps + (kbps-last.kbps)/4
	}
	b.velaDelivery[key] = velaDeliveryLimit{kbps, now}
}

func (b *Broker) velaOpeningSet(ps *core.PlaySession, s *brokerSession, request *core.HLSRequest, dec core.Decision, hint *frontend.VelaABRHint, hardCap int) (core.Decision, []core.QualityVariant, []core.QualityLimitation, string) {
	policy := b.velaOpeningPolicy(s, ps, hint)
	request.VelaOpening = policy

	// A viewport influences the opening encode selection. The ladder still
	// includes policy-eligible renditions at the source size.
	policy.MaxWidth, policy.MaxHeight = hint.Viewport.Width, hint.Viewport.Height
	if dec.VideoCopy {
		peak := transcode.VerifiedCopyPeakKbps(ps.Info, request.SegmentDuration)
		if !s.caps.Remote && hint.NetworkClass != "metered" {
			// When the switching clock is unverified, keep the original
			// on a standalone copy timeline with separate fixed choices.
			copyPeak := transcode.HLSCopyPeakKbps(ps.Info, request.SegmentDuration)
			if peak <= 0 && (policy.RouteKbps == 0 && policy.SustainableKbps == 0 || copyPeak > 0 && policy.Fits(copyPeak)) &&
				(hardCap == 0 || copyPeak > 0 && copyPeak <= hardCap) {
				request.VelaOpening = nil
				return dec, nil, nil, "local_video_copy"
			}
			// A capable LAN client can start with a verified copy clock
			// before it has any delivery history.
			policy.Uncertain, policy.SeedHeight = false, 0
		}
		if policy.Uncertain || peak <= 0 || !policy.Fits(peak) || (hardCap > 0 && peak > hardCap) {
			if encoded, ok := b.budgetedHLSEncode(ps, s, dec, hardCap); ok {
				if peak > 0 && (hardCap == 0 || peak <= hardCap) {
					encoded.ClientOpeningCopyKbps = peak
				}
				dec = encoded
			} else {
				return dec, nil, nil, "bitrate_limit"
			}
		}
	}
	if !dec.VideoCopy {
		copyPeak := dec.ClientOpeningCopyKbps
		dec = b.adaptiveVideoDecision(ps, s, dec)
		dec.ClientOpeningCopyKbps = copyPeak
	}
	return b.adaptiveVariants(ps, s, dec, hardCap)
}
