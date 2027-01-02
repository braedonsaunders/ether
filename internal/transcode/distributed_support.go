package transcode

import (
	"cmp"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// SupportsDistributedRequest checks the actual normalized command dependencies
// against startup-probed inventory. It performs no source, process, assignment
// or reservation work. Transport capability/policy checks remain mandatory too.
// The same fixed dedicated Manager must be used for preflight and actual start;
// this is not a promise of future capacity or successful device/process execution.
func (m *Manager) SupportsDistributedRequest(req core.HLSRequest) bool {
	return m.DistributedRefusal(req) == ""
}

// DistributedConverting is how many videos this server converts right now for
// plays other than the named transcode session and play.
func (m *Manager) DistributedConverting(session, play string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.encodingWithoutLocked(session, play)
}

// DistributedRefusal names what keeps this converter from req, "" when nothing does.
func (m *Manager) DistributedRefusal(req core.HLSRequest) string {
	return m.distributedRefusal(m.hardware(), req)
}

func (m *Manager) distributedRefusal(st *hardwareState, req core.HLSRequest) string {
	req = ForAnotherNode(req)
	if !ValidDistributedRamp(req) || m == nil || req.RecoveryStart != nil || len(req.Info.Streams) > 64 || len(req.Info.Chapters) > 128 || req.StartOffset < 0 || req.SegmentDuration < 0 || req.SegmentDuration > time.Minute || req.LiveInput || req.ArchiveInput || req.CopyTimestamps || len(req.SlateText) > 0 || len(req.InputHeaders) > 0 || req.InputLease != nil || !ValidateDistributedKeyframes(req.Info) || !distributedRequestSize(req) {
		return "request shape"
	}
	if req.Info.Estimated {
		return "the film has not been examined yet"
	}
	for _, stream := range req.Info.Streams {
		if stream.External || stream.ExternalURL != "" {
			return "external stream"
		}
	}
	if req.Decision.BurnSubtitles && !BurnedSourceSubtitle(req.Info, req.Decision) {
		return "subtitles to burn in"
	}
	if req.Decision.Kind != core.DecisionRemux && req.Decision.Kind != core.DecisionTranscode || len(req.Decision.AudioFilters) > 0 || !SupportsDistributedEnhancement(req.Decision.Enhancement) {
		return "decision"
	}
	m.mu.Lock()
	cfg, closed := m.cfg, m.closed
	m.mu.Unlock()
	if closed || cfg.SpikeGovernor || (cfg.RTXVideo.Mode != "" && cfg.RTXVideo.Mode != "off") {
		return "converter closed or set to enhance video"
	}
	if videoOffForRequest(cfg, req) && req.Decision.EncodesVideo(req.Info) {
		return "video conversion is off"
	}
	if st == nil {
		st = m.hardware()
	}
	f := st.feat
	for _, need := range []struct {
		name string
		have bool
	}{
		{"muxers", len(f.muxers) > 0}, {"demuxers", len(f.demuxers) > 0}, {"decoders", len(f.decoders) > 0}, {"bitstream filters", len(f.bsfs) > 0},
		{"http", f.inputProtocols["http"]}, {"https", f.inputProtocols["https"]}, {"tcp", f.inputProtocols["tcp"]}, {"tls", f.inputProtocols["tls"]},
	} {
		if !need.have {
			return "ffmpeg did not tell of its " + need.name
		}
	}
	input := req.Info.Container
	switch input {
	case "mkv":
		input = "matroska"
	case "mp4", "m4v", "m4a", "3gp", "3g2", "mj2":
		input = "mov"
	case "ts":
		input = "mpegts"
	}
	if !f.demuxers[input] {
		return "ffmpeg can't read this container"
	}
	proto := req.Protocol
	if proto == "" {
		proto = core.ProtocolHLS
	}
	if proto != core.ProtocolHLS && proto != core.ProtocolDASH && proto != core.ProtocolHTTP {
		return "protocol"
	}
	d := req.Decision
	if v := req.Info.Video(); v == nil {
		d.VideoCopy = false
	} else if d.VideoCopy && d.VideoCodec == "" {
		d.VideoCodec = v.Codec
	}
	if d.AudioStream < 0 {
		if a := pickAudio(req.Info, -1); a != nil {
			d.AudioStream = a.Index
		}
	}
	if a := findStream(req.Info, d.AudioStream, "audio"); a != nil && d.AudioCopy && d.AudioCodec == "" {
		d.AudioCodec = a.Codec
	}
	if proto == core.ProtocolDASH {
		d = dashDecision(req.Info, d)
	}
	if proto == core.ProtocolHTTP {
		d.Container = httpVideoContainer(d.Container)
		if a := findStream(req.Info, d.AudioStream, "audio"); a != nil && d.Container == ContainerMatroska && d.AudioCopy && strings.EqualFold(a.Codec, "aac") {
			d.AudioCopy = false
			d.AudioCodec = "aac"
		}
	} else if proto != core.ProtocolDASH && d.Container != ContainerFMP4 && d.Container != ContainerMPEGTS && d.Container != ContainerMatroska {
		d.Container = segmentContainer(d.VideoCodec, d.AudioCodec)
	}
	if d.EncodesVideo(req.Info) && d.VideoCodec == "" {
		d.VideoCodec = "h264"
	}
	if !d.AudioCopy && d.AudioCodec == "" {
		d.AudioCodec = "aac"
	}
	if d.VideoCopy && (d.ToneMap || (d.ConvertDolbyVision && st.doviTool == "")) {
		return "copied video needs changes"
	}
	decisions := []core.Decision{d}
	if proto != core.ProtocolHTTP {
		adapt := adaptiveFromConfig(cfg)
		adapt.LadderSDRHEVC = m.useSDRHEVCLadderFor(st, req, proto, d)
		rungs := buildRungs(req.Info, d, adapt)
		if proto == core.ProtocolHLS && d.Container == ContainerMatroska && len(rungs) > 1 {
			rungs = rungs[:1]
		}
		if proto == core.ProtocolDASH && findStream(req.Info, d.AudioStream, "audio") == nil && len(rungs) > 1 {
			rungs = rungs[:1]
		}
		for _, r := range rungs {
			decisions = append(decisions, r.decision)
		}
	}
	for _, decision := range decisions {
		// Muxers can auto-insert these BSFs without spelling them in argv.
		if decision.VideoCopy && decision.Container == ContainerMPEGTS {
			if v := req.Info.Video(); v != nil && (v.Codec == "h264" || v.Codec == "hevc") && !f.bsfs[v.Codec+"_mp4toannexb"] {
				return "copied video in MPEG-TS"
			}
		}
		if a := findStream(req.Info, decision.AudioStream, "audio"); a != nil && decision.AudioCopy && a.Codec == "aac" && decision.Container == ContainerFMP4 && (req.Info.Container == "mpegts" || req.Info.Container == "aac") && !f.bsfs["aac_adtstoasc"] {
			return "copied AAC sound"
		}
		if !distributedMuxCodecs(req.Info, decision) {
			return "codec does not fit the container"
		}
		if decision.EncodesVideo(req.Info) {
			v := req.Info.Video()
			if v == nil || !distributedDecoder(f, v.Codec) || !f.hasFilter("scale") {
				return "decoder for the video"
			}
			codec := decision.VideoCodec
			if codec == "" {
				codec = "h264"
			}
			if codec != "h264" && codec != "hevc" {
				return "target video codec"
			}
			enc, _ := videoEncoder(codec, st.hw, f)
			// The archived ramp splice proof covers the software H264 clock.
			// Hardware and HEVC retain their existing steady private contract.
			if req.Ramp.Segments > 0 && enc != "libx264" {
				return "quick start on a hardware converter"
			}
			if !f.hasEncoder(enc) || (codec == "hevc" && enc == "libx264") {
				return "video encoder"
			}
		}
		if a := findStream(req.Info, decision.AudioStream, "audio"); a != nil && !decision.AudioCopy && (!distributedDecoder(f, a.Codec) || !f.hasFilter("aresample")) {
			return "decoder for the sound"
		}
		if MuxedSourceSubtitle(req.Info, decision, proto) {
			track := findStream(req.Info, decision.SubtitleStream, "subtitle")
			if matroskaSubtitleCodec(track.Codec) != "copy" && !distributedDecoder(f, track.Codec) {
				return "subtitle format"
			}
		}
		spec := runSpec{Info: req.Info, Decision: decision, Protocol: proto, Start: req.StartOffset, SegDur: req.SegmentDuration, Accel: st.hw, Features: f, Dir: "distributed-plan", Playlist: "index.m3u8", InitName: "init.mp4"}
		if decision.BurnSubtitles {
			sub := findStream(req.Info, decision.SubtitleStream, "subtitle")
			if reason := distributedBurnRefusal(f, sub.Codec); reason != "" {
				return reason
			}
			if IsTextSubtitle(sub.Codec) {
				spec.TextBurnPath = "distributed-plan/track.ass"
			}
		}
		if v := req.Info.Video(); v != nil && !decision.VideoCopy {
			if planVideo(spec, v).err != nil {
				return "picture size, depth or filters"
			}
		}
		for _, index := range req.TextSubtitleStreams {
			if sub := findStream(req.Info, index, "subtitle"); sub == nil || !distributedDecoder(f, sub.Codec) {
				return "subtitle format"
			}
		}
		if req.SoftSubtitleStream != nil {
			if proto == core.ProtocolHTTP {
				return "subtitles over HTTP"
			}
			sub := findStream(req.Info, *req.SoftSubtitleStream, "subtitle")
			if sub == nil || !IsTextSubtitle(sub.Codec) || !distributedDecoder(f, sub.Codec) {
				return "subtitle format"
			}
			spec.SoftSubtitlePath = "distributed-plan/subtitle.ass"
			spec.SoftSubtitleIndex = *req.SoftSubtitleStream
		}
		if !distributedCommandSupported(buildArgs(spec), f) {
			return "ffmpeg options"
		}
		if req.Ramp.Segments > 0 {
			rampSpec := spec
			rampSpec.AuthoredTimeline, rampSpec.RampClock = true, true
			rampSpec.InBandHeaders = decision.Container == ContainerFMP4
			for _, fast := range []bool{false, true} {
				rampSpec.FastStart = fast
				if fast {
					rampSpec.SegDur = req.Ramp.Duration
				} else {
					rampSpec.SegDur = req.SegmentDuration
				}
				for _, start := range []time.Duration{0, 8 * time.Second} {
					rampSpec.Start = start
					if !distributedCommandSupported(buildArgs(rampSpec), f) {
						return "quick start options"
					}
				}
			}
		}
		// Segment seeks are advertised: validate the extra seek-time bitstream
		// dependencies even when this particular start begins at zero.
		if spec.Start == 0 {
			spec.Start = time.Second
			if !distributedCommandSupported(buildArgs(spec), f) {
				return "seek options"
			}
		}
	}
	return ""
}

// DistributedHardwareEncoder reports the encoder selected by this Manager's
// startup-verified hardware inventory for the exact supported request. The same
// planner validates its codec, picture size/depth/profile, filters and muxers;
// a software fallback never advertises hardware just because a GPU is present.
// This performs no process, source or reservation work.
func (m *Manager) DistributedHardwareEncoder(req core.HLSRequest) string {
	if m == nil || req.Decision.VideoCopy || req.Info.Video() == nil {
		return ""
	}
	st := m.hardware()
	if m.distributedRefusal(st, req) != "" {
		return ""
	}
	encoder, hardware := videoEncoder(req.Decision.VideoCodec, st.hw, st.feat)
	if !hardware || !st.feat.hasEncoder(encoder) {
		return ""
	}
	return encoder
}

// BurnedSourceSubtitle reports that d draws a track of the film's own file into
// the picture, which a converter on another server reads from its input.
func BurnedSourceSubtitle(info core.MediaInfo, d core.Decision) bool {
	if !d.BurnSubtitles || d.VideoCopy {
		return false
	}
	sub := findStream(info, d.SubtitleStream, "subtitle")
	return sub != nil && !sub.External && sub.ExternalURL == "" && sub.Index >= 0 && (IsImageSubtitle(sub.Codec) || IsTextSubtitle(sub.Codec))
}

// distributedBurnRefusal names what keeps a converter from drawing codec. An
// encoder without the filter would leave the subtitles out without a word.
func distributedBurnRefusal(f features, codec string) string {
	name := core.SubtitleCodecName(codec)
	if IsImageSubtitle(name) {
		decoder := map[string]string{"pgs": "pgssub", "vobsub": "dvdsub"}[name]
		if !f.hasFilter("overlay") || !f.decoders[cmp.Or(decoder, name)] {
			return "picture subtitles"
		}
		return ""
	}
	// The track is taken out of the file as SubRip or ASS before it is drawn.
	script := "ass"
	if name == "subrip" {
		script = "srt"
	}
	if !f.hasFilter("subtitles") || !f.muxers[script] || !distributedDecoder(f, name) || name != "ass" && name != "subrip" && !f.encoders["ass"] {
		return "text subtitles to burn in"
	}
	return ""
}

func distributedDecoder(f features, codec string) bool {
	if f.decoders[codec] {
		return true
	}
	switch codec {
	case "av1":
		return f.decoders["libdav1d"] || f.decoders["libaom-av1"]
	case "srt", "subrip":
		return f.decoders["subrip"] || f.decoders["srt"]
	case "ssa":
		return f.decoders["ass"]
	}
	return false
}

// Reject unknown combinations instead of using a muxer name as proof that every
// codec can be copied into it. This is conservative admission, never a codec swap.
func distributedMuxCodecs(info core.MediaInfo, d core.Decision) bool {
	video, audio := d.VideoCodec, d.AudioCodec
	if v := info.Video(); v != nil && d.VideoCopy {
		video = v.Codec
	}
	if a := findStream(info, d.AudioStream, "audio"); a != nil && d.AudioCopy {
		audio = a.Codec
	}
	switch d.Container {
	case ContainerMPEGTS:
		if info.Video() != nil && video != "h264" && video != "hevc" && video != "mpeg2video" {
			return false
		}
		if findStream(info, d.AudioStream, "audio") != nil && audio != "aac" && audio != "ac3" && audio != "eac3" && audio != "mp2" && audio != "mp3" {
			return false
		}
	case ContainerFMP4:
		if info.Video() != nil && !hlsVideoOK(video) {
			return false
		}
		if findStream(info, d.AudioStream, "audio") != nil && !hlsAudioOK(audio) {
			return false
		}
	case ContainerMatroska:
		if info.Video() != nil && video != "h264" && video != "hevc" && video != "av1" && video != "vp9" && video != "mpeg4" && video != "mpeg2video" {
			return false
		}
		if findStream(info, d.AudioStream, "audio") != nil && !hlsAudioOK(audio) && audio != "dts" && audio != "truehd" && audio != "pcm_s16le" && audio != "pcm_s24le" {
			return false
		}
	default:
		return false
	}
	return true
}

func distributedCommandSupported(args []string, f features) bool {
	for i := 0; i+1 < len(args); i++ {
		flag, value := args[i], args[i+1]
		switch flag {
		case "-c:v", "-c:a", "-c:s":
			if value != "copy" && !f.encoders[value] {
				return false
			}
		case "-f", "-segment_format":
			if !f.muxers[value] {
				return false
			}
			if value == "dash" && !f.muxers["mp4"] {
				return false
			}
		case "-hls_segment_type":
			mux := value
			if mux == "fmp4" {
				mux = "mp4"
			}
			if !f.muxers[mux] {
				return false
			}
		case "-vf", "-af", "-filter_complex":
			if !distributedFilterList(value, f.filters) {
				return false
			}
		case "-bsf:v", "-bsf:a", "-bsf:s":
			if !distributedFilterList(value, f.bsfs) {
				return false
			}
		case "-hwaccel":
			if value != "none" && !f.hwaccels[value] {
				return false
			}
		}
	}
	// HLS defaults its child muxer to MPEG-TS without an explicit segment type.
	if argumentValue(args, "-f") == "hls" && argumentValue(args, "-hls_segment_type") == "" && !f.muxers["mpegts"] {
		return false
	}
	return true
}
func argumentValue(args []string, flag string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			return args[i+1]
		}
	}
	return ""
}

// Parse only filter separators outside quoted/escaped expressions and brackets.
// This reads our generated plan, not caller-provided filter expressions.
func distributedFilterList(graph string, inventory map[string]bool) bool {
	start, quote, depth, escaped := 0, rune(0), 0, false
	check := func(part string) bool {
		part = strings.TrimSpace(part)
		for strings.HasPrefix(part, "[") {
			end := strings.IndexByte(part, ']')
			if end < 0 {
				return false
			}
			part = strings.TrimSpace(part[end+1:])
		}
		end := strings.IndexAny(part, "=[:")
		if end >= 0 {
			part = part[:end]
		}
		return inventoryName(part) && inventory[part]
	}
	for i, c := range graph {
		if escaped {
			escaped = false
			continue
		}
		if c == '\\' {
			escaped = true
			continue
		}
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			continue
		}
		if c == '(' {
			depth++
		}
		if c == ')' {
			depth--
		}
		if depth < 0 {
			return false
		}
		if (c == ',' || c == ';') && depth == 0 {
			if !check(graph[start:i]) {
				return false
			}
			start = i + 1
		}
	}
	return quote == 0 && depth == 0 && !escaped && check(graph[start:])
}
