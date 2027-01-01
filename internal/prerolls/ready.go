package prerolls

import (
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	// maxCopyKbps is the peak bitrate conversion allows plus its audio
	// track, so a copied clip is never heavier than a converted one.
	maxCopyKbps = 12_000 + 192
	// maxCopyFrameRate is the H.264 Level 4.1 limit at 1080p.
	maxCopyFrameRate = 30.1
)

// videoReady reports whether the clip's picture already meets what
// conversion guarantees (H.264 up to High Level 4.1, 8-bit 4:2:0
// progressive SDR, at most 1080p), so it can be copied instead of encoded.
// A fact the probe did not report means no: the clip is converted.
func videoReady(info *core.MediaInfo) bool {
	v := info.Video()
	if v == nil || !strings.EqualFold(v.Codec, "h264") {
		return false
	}
	switch strings.ToLower(v.Profile) {
	case "high", "main", "constrained baseline":
	default:
		return false
	}
	if v.Level <= 0 || v.Level > 41 || v.PixelFormat != "yuv420p" || v.BitDepth > 8 {
		return false
	}
	if v.Width <= 0 || v.Height <= 0 || v.Width > 1920 || v.Height > 1080 || v.Width%2 != 0 || v.Height%2 != 0 {
		return false
	}
	if v.Interlaced || (v.ProbedInterlaced != nil && *v.ProbedInterlaced) || (v.FieldOrder != "" && v.FieldOrder != "progressive") {
		return false
	}
	if v.VariableFrameRate || v.FrameRate <= 0 || v.FrameRate > maxCopyFrameRate || v.InBandParameterSets {
		return false
	}
	if v.Rotation != nil && *v.Rotation != 0 {
		return false
	}
	if v.DolbyVision || v.ColorTransfer == "smpte2084" || v.ColorTransfer == "arib-std-b67" {
		return false
	}
	switch v.SampleAspectRatio {
	case "", "1:1", "0:1":
	default:
		return false
	}
	kbps := info.BitrateKbps
	if kbps <= 0 {
		kbps = v.BitrateKbps
	}
	return kbps > 0 && kbps <= maxCopyKbps
}

// firstAudio is the track conversion keeps, nil when the clip is silent.
func firstAudio(info *core.MediaInfo) *core.StreamInfo {
	for i := range info.Streams {
		if info.Streams[i].Type == "audio" && !info.Streams[i].External {
			return &info.Streams[i]
		}
	}
	return nil
}

// audioReady reports whether the clip's sound is already AAC-LC stereo at
// 48 kHz, the track conversion writes.
func audioReady(info *core.MediaInfo) bool {
	a := firstAudio(info)
	return a != nil && strings.EqualFold(a.Codec, "aac") && strings.EqualFold(a.Profile, "LC") &&
		a.Channels == 2 && a.SampleRate == 48000 && !a.AACProgramConfig
}
