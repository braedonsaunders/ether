package transcode

import "github.com/braedonsaunders/ether/internal/core"

// PreviewDecoderConfig returns what StreamInfo.PreviewDecoderConfig would be
// for the video track whose sample description (the content of an MP4's stsd
// box) this is. Facts from FFprobe or from the store don't have it.
func PreviewDecoderConfig(stsd []byte) (codec, config string) {
	if len(stsd) < 8 {
		return "", ""
	}
	entries, err := readBoxes(stsd, 8, len(stsd))
	if err != nil || len(entries) != 1 {
		return "", "" // with several, each part of the film can need another one
	}
	var video core.StreamInfo
	if mp4Video(stsd, entries[0], &video) != nil {
		return "", ""
	}
	return video.Codec, video.PreviewDecoderConfig
}
