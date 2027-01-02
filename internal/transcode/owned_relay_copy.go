package transcode

import (
	"fmt"
	"path/filepath"
	"strconv"
)

// HLS's fMP4 muxer buffers the whole cut in memory. The segment muxer
// keeps the same keyframe cut grid, but writes short MP4 fragments to disk
// inside each cut. Only its completed entries go to the HLS collector.
func relayCopyMuxArgs(s runSpec) []string {
	options := "movflags=+delay_moov+frag_custom+frag_keyframe+default_base_moof+skip_trailer:frag_duration=250000:flush_packets=1:avoid_negative_ts=make_non_negative"
	if s.keepsCopiedDV8() {
		options += ":strict=unofficial"
	}
	if s.copiesMP4DV8ToHLS() {
		options += ":write_tmcd=0"
	}
	if s.VideoTimescale != 0 {
		options += ":video_track_timescale=" + strconv.FormatUint(uint64(s.VideoTimescale), 10)
	}
	return []string{
		"-avoid_negative_ts", "disabled", "-max_muxing_queue_size", "4096",
		"-f", "segment", "-segment_format", "mp4", "-segment_format_options", options,
		"-individual_header_trailer", "0", "-reference_stream", "v:0",
		"-segment_time", secs(liveCopyCut(s.Info, s.SegDur)), "-segment_start_number", strconv.Itoa(s.StartSeg),
		"-segment_list_type", "m3u8", "-segment_list", filepath.Join(s.Dir, s.Playlist),
		filepath.Join(s.Dir, "%05d.m4s"),
	}
}

// The continuous MP4 writer puts its init at the front of the first cut.
// Lift it out before the normal HLS init/segment checks and publication.
func extractRelayCopyInit(path, initPath string) error {
	b, err := readMuxOutput(path)
	if err != nil {
		return err
	}
	boxes, err := readBoxes(b, 0, len(b))
	if err != nil {
		return err
	}
	for _, box := range boxes {
		if box.typ == "moov" && box.end < len(b) {
			if err := writeFileAtomic(initPath, b[:box.end]); err != nil {
				return err
			}
			return writeFileAtomic(path, b[box.end:])
		}
	}
	return fmt.Errorf("transcode: relay copy cut has no MP4 init and media")
}
