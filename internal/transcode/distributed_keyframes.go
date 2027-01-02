package transcode

import (
	"encoding/json"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
)

const MaxDistributedKeyframes = 1024

// ValidateDistributedKeyframes checks a complete lossless index. It never sorts,
// truncates or downsamples source metadata to make a request fit admission.
func ValidateDistributedKeyframes(info core.MediaInfo) bool {
	if len(info.Keyframes) > MaxDistributedKeyframes {
		return false
	}
	for i, p := range info.Keyframes {
		if p.Offset < 0 || p.Time < 0 {
			return false
		}
		if i > 0 && (p.Offset < info.Keyframes[i-1].Offset || p.Time < info.Keyframes[i-1].Time) {
			return false
		}
	}
	return true
}

// ForAnotherNode returns req as another node needs it. Converted video is cut
// by time and keyed by the encoder, so the source index is left out when neither
// the decision nor any quality variant copies the video. The index is removed
// whole, never shortened. A conversion that burns in a picture subtitle still
// has to know where its picture can begin to be decoded (burnedPictureSeek),
// and is given the times alone. A subtitle file beside the film is this
// server's to deliver: one nobody selected is nothing a converter reads, and is
// left out too. req is a copy: the caller keeps its own index and tracks.
func ForAnotherNode(req core.HLSRequest) core.HLSRequest {
	req.Info.Streams = withoutUnselectedSidecars(req)
	if !req.Decision.EncodesVideo(req.Info) {
		return req
	}
	for _, variant := range req.QualityVariants {
		if variant.Decision.VideoCopy {
			return req
		}
	}
	switch {
	case !burnsSourcePicture(req):
		req.Info.KeyframeTimes = nil
	case req.Info.Container != "mpegts" && req.Info.Container != "mpeg":
		// A transport stream is sought without an index. A request that was
		// read back from the store has its times already and no index.
		if times := packKeyframeTimes(req.Info); times != nil {
			req.Info.KeyframeTimes = times
		}
	}
	req.Info.Keyframes = nil
	// Better to do without them than to be too long for the other server.
	if req.Info.KeyframeTimes != nil && distributedRequestBytes(req) > (64<<10)-16384 {
		req.Info.KeyframeTimes = nil
	}
	return req
}

func burnsSourcePicture(req core.HLSRequest) bool {
	sub := findStream(req.Info, req.Decision.SubtitleStream, "subtitle")
	return BurnedSourceSubtitle(req.Info, req.Decision) && IsImageSubtitle(sub.Codec)
}

// withoutUnselectedSidecars leaves req's own slice as it is.
func withoutUnselectedSidecars(req core.HLSRequest) []core.StreamInfo {
	unused := func(s core.StreamInfo) bool {
		return s.Type == "subtitle" && (s.External || s.ExternalURL != "") && s.Index != req.Decision.SubtitleStream &&
			(req.SoftSubtitleStream == nil || s.Index != *req.SoftSubtitleStream) && !slices.Contains(req.TextSubtitleStreams, s.Index) &&
			!slices.ContainsFunc(req.QualityVariants, func(v core.QualityVariant) bool { return v.Decision.SubtitleStream == s.Index })
	}
	if !slices.ContainsFunc(req.Info.Streams, unused) {
		return req.Info.Streams
	}
	return slices.DeleteFunc(slices.Clone(req.Info.Streams), unused)
}

func distributedRequestSize(req core.HLSRequest) bool {
	return distributedRequestBytes(req) <= (64<<10)-8192
}

func distributedRequestBytes(req core.HLSRequest) int {
	// MediaInfo intentionally excludes indexes from ordinary JSON. Admission must
	// count the same explicit complete index that the private protocol transports.
	payload := struct {
		Request   core.HLSRequest
		Keyframes []core.KeyframePoint
	}{req, req.Info.Keyframes}
	b, err := json.Marshal(payload)
	if err != nil {
		return 64 << 10
	}
	return len(b)
}
