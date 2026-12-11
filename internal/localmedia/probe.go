package localmedia

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// ProbeVersion is the stored-probe format generation. A stored probe
// with a different version is treated as absent and re-probed by the
// next scan job.
const ProbeVersion = 1

// Probe is the one cheap read of a local file at import (spec item 6):
// the full ffprobe MediaInfo (codecs, resolution, HDR10/HLG/Dolby
// Vision profile, audio and subtitle tracks with language and forced
// flags, chapters, duration) plus the derived facts frontends label
// but ffprobe does not name directly: Atmos, DTS:X, and signs/songs
// subtitle tracks.
type Probe struct {
	Version int            `json:"v"`
	Info    core.MediaInfo `json:"info"`
	Atmos   bool           `json:"atmos,omitempty"`
	DTSX    bool           `json:"dtsx,omitempty"`
	// SignsSongs lists subtitle stream indexes (into Info.Streams)
	// whose title marks them as signs-and-songs tracks.
	SignsSongs []int `json:"signsSongs,omitempty"`
}

// NewProbe wraps a probed MediaInfo, deriving Atmos, DTS:X and
// signs/songs facts from its streams.
func NewProbe(info core.MediaInfo) Probe {
	p := Probe{Version: ProbeVersion, Info: info}
	p.Info.Estimated = false
	// Keyframes and copy timelines are session artefacts, not import
	// facts; never persist them.
	p.Info.Keyframes, p.Info.CopyTimeline = nil, nil
	for i, st := range p.Info.Streams {
		switch st.Type {
		case "audio":
			if IsAtmosStream(st) {
				p.Atmos = true
			}
			if IsDTSXStream(st) {
				p.DTSX = true
			}
		case "subtitle":
			if IsSignsSongsStream(st) {
				p.SignsSongs = append(p.SignsSongs, i)
			}
		}
	}
	return p
}

// Marshal renders the probe for SetProbe.
func (p Probe) Marshal() (json.RawMessage, error) { return json.Marshal(p) }

// ParseProbe reads a stored probe. ok is false for empty, corrupt or
// other-version data.
func ParseProbe(raw string) (Probe, bool) {
	if raw == "" {
		return Probe{}, false
	}
	var p Probe
	if json.Unmarshal([]byte(raw), &p) != nil || p.Version != ProbeVersion {
		return Probe{}, false
	}
	return p, true
}

// IsAtmosStream reports a Dolby Atmos audio stream: E-AC-3 JOC or
// TrueHD with Atmos, as ffprobe names them in Profile or the track
// title (the same evidence the Vela frontend accepts).
func IsAtmosStream(st core.StreamInfo) bool {
	if st.Type != "audio" {
		return false
	}
	return strings.Contains(strings.ToLower(st.Profile), "atmos") ||
		strings.Contains(strings.ToLower(st.Title), "atmos")
}

// IsDTSXStream reports a DTS:X audio stream. ffprobe names its
// profile "DTS:X" (or "DTS-HD MA + DTS:X"); some muxers only carry it
// in the track title.
func IsDTSXStream(st core.StreamInfo) bool {
	if st.Type != "audio" {
		return false
	}
	prof := strings.ToLower(st.Profile)
	return strings.Contains(prof, "dts:x") || strings.Contains(prof, "dts-x") ||
		strings.Contains(strings.ToLower(st.Title), "dts:x") ||
		strings.Contains(strings.ToLower(st.Title), "dts-x")
}

// IsSignsSongsStream reports a signs-and-songs subtitle track, as
// anime muxers title them.
func IsSignsSongsStream(st core.StreamInfo) bool {
	if st.Type != "subtitle" {
		return false
	}
	t := strings.ToLower(st.Title)
	return strings.Contains(t, "signs") && strings.Contains(t, "songs") ||
		strings.Contains(t, "signs/songs") || strings.Contains(t, "s/s")
}

// HDRKind names the HDR flavour of the primary video stream in plain
// terms: "dolby-vision", "hdr10", "hlg" or "" for SDR/unknown.
func (p Probe) HDRKind() string {
	v := p.Info.Video()
	if v == nil {
		return ""
	}
	switch {
	case v.DolbyVision:
		return "dolby-vision"
	case v.ColorTransfer == "smpte2084":
		return "hdr10"
	case v.ColorTransfer == "arib-std-b67":
		return "hlg"
	}
	return ""
}

// ApplyTo overrides the file-name facts of a release with probe facts
// (spec item 6: LocalReleases uses the probe over the name). Only
// facts the probe actually read are written; a probe that never saw
// a video stream leaves the name's claims alone.
func (p Probe) ApplyTo(info *core.ReleaseInfo) {
	if info == nil {
		return
	}
	if v := p.Info.Video(); v != nil {
		if v.Height > 0 {
			info.Height = v.Height
		}
		if v.Codec != "" {
			info.VideoCodec = v.Codec
		}
		info.HDR10 = v.ColorTransfer == "smpte2084" || info.HDR10 && v.ColorTransfer == ""
		info.DolbyVision = v.DolbyVision
	}
	audioSeen := false
	var langs []string
	for _, st := range p.Info.Streams {
		if st.Type != "audio" {
			continue
		}
		if !audioSeen {
			audioSeen = true
			if st.Codec != "" {
				info.AudioCodec = st.Codec
			}
			if st.ChannelLayout != "" {
				info.Channels = st.ChannelLayout
			}
		}
		if st.Language != "" {
			langs = append(langs, st.Language)
		}
	}
	if audioSeen {
		info.Atmos = p.Atmos
		if len(langs) > 0 {
			info.Languages = langs
		}
	}
	if p.Info.Container != "" {
		info.Container = p.Info.Container
	}
}

// ClientMediaInfo prepares the stored MediaInfo for frontend metadata and
// edition responses, filling Size/FileSize from the file row when absent and
// propagating probe-level Atmos/DTS:X flags onto untagged primary audio streams.
func (p Probe) ClientMediaInfo(fileSize int64) core.MediaInfo {
	info := p.Info
	info.Estimated = false
	if info.Size <= 0 && fileSize > 0 {
		info.Size = fileSize
	}
	if info.FileSize <= 0 && info.Size > 0 {
		info.FileSize = info.Size
	}
	if len(info.Streams) > 0 {
		streams := make([]core.StreamInfo, len(info.Streams))
		copy(streams, info.Streams)
		if p.Atmos || p.DTSX {
			hasAtmos, hasDTSX := false, false
			for _, st := range streams {
				if IsAtmosStream(st) {
					hasAtmos = true
				}
				if IsDTSXStream(st) {
					hasDTSX = true
				}
			}
			for i := range streams {
				if streams[i].Type != "audio" {
					continue
				}
				if p.Atmos && !hasAtmos {
					if streams[i].Profile == "" {
						streams[i].Profile = "Dolby Atmos"
					} else {
						streams[i].Profile += " + Dolby Atmos"
					}
					hasAtmos = true
				}
				if p.DTSX && !hasDTSX && strings.HasPrefix(strings.ToLower(streams[i].Codec), "dts") {
					if streams[i].Profile == "" {
						streams[i].Profile = "DTS:X"
					} else {
						streams[i].Profile += " + DTS:X"
					}
					hasDTSX = true
				}
			}
		}
		info.Streams = streams
	}
	return info
}

// FileProbe returns a file's stored probe, ok=false until the scan
// job has probed it. One indexed row read.
func (s *Service) FileProbe(ctx context.Context, fileID int64) (Probe, bool, error) {
	f, err := s.GetFile(ctx, fileID)
	if err != nil {
		return Probe{}, false, err
	}
	p, ok := ParseProbe(f.Probe)
	return p, ok, nil
}

// MediaInfoOf returns a file's probed MediaInfo for frontend media
// info, ok=false when the file has not been probed.
func (s *Service) MediaInfoOf(ctx context.Context, fileID int64) (core.MediaInfo, bool, error) {
	f, err := s.GetFile(ctx, fileID)
	if err != nil {
		return core.MediaInfo{}, false, err
	}
	p, ok := ParseProbe(f.Probe)
	if !ok {
		return core.MediaInfo{}, false, nil
	}
	return p.ClientMediaInfo(f.Size), true, nil
}

// ReleaseMediaInfo returns the stored MediaInfo for a native local-file
// release ("local-file:<id>"), ok=false when rel is not a local file or has no
// stored probe. One primary-key read, zero ffprobe calls.
func (s *Service) ReleaseMediaInfo(ctx context.Context, rel core.Release) (core.MediaInfo, bool) {
	if s == nil {
		return core.MediaInfo{}, false
	}
	fileID, ok := ParseGUID(rel.GUID)
	if !ok {
		return core.MediaInfo{}, false
	}
	info, ok, err := s.MediaInfoOf(ctx, fileID)
	if err != nil || !ok {
		return core.MediaInfo{}, false
	}
	if rel.Size > info.Size {
		info.Size = rel.Size
		info.FileSize = rel.Size
	}
	return info, true
}

// probeKindEligible: video files and .iso images are probed at the
// file itself; disc folders at their main feature (see DiscFeature);
// .strm files are never opened by import work (spec item 7, Arr
// parity).
func probeKindEligible(k Kind) bool { return k == KindVideo || k == KindDisc }

// FilesNeedingProbe lists files of one root that have no usable
// stored probe — new files, changed files (their probe is cleared
// when the scanner sees new bytes), and other-version probes. An
// unchanged file with a current probe is never listed, so it is
// never re-probed. Scan-job only.
func (s *Service) FilesNeedingProbe(ctx context.Context, rootID int64, limit int) ([]File, error) {
	if limit <= 0 || limit > 2000 {
		limit = 500
	}
	// Ignored files are skipped, except stacked parts (they are
	// stored ignored) whose durations the release needs. The probe
	// filter lives in SQL (with LIMIT) so a huge library never
	// streams its rows to find unprobed files; ParseProbe below is
	// the final guard. The version prefix mirrors Probe.Marshal.
	rows, err := s.db.QueryContext(ctx, `SELECT `+fileCols+` FROM local_files f
		WHERE f.root_id=? AND f.missing_since=0 AND f.unreadable=0 AND f.kind IN (?,?)
		AND NOT (f.kind=? AND lower(f.relpath) LIKE '%.iso')
		AND (f.probe IS NULL OR f.probe='' OR substr(f.probe,1,7)<>'{"v":1,')
		AND (f.match_state<>'ignored' OR EXISTS (SELECT 1 FROM local_file_parts p
			JOIN local_files o ON o.id=p.file_id WHERE o.root_id=f.root_id AND p.relpath=f.relpath))
		ORDER BY f.id LIMIT ?`, rootID, int(KindVideo), int(KindDisc), int(KindDisc), limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []File
	for rows.Next() {
		f, err := scanFile(rows)
		if err != nil {
			return nil, err
		}
		if _, ok := ParseProbe(f.Probe); ok {
			continue
		}
		out = append(out, f)
		if len(out) >= limit {
			break
		}
	}
	return out, rows.Err()
}
