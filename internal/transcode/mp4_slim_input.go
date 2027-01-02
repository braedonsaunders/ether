package transcode

import (
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// MP4KeepTracksInputQuery selects the playback loopback's view of an MP4 in
// which only the listed tracks keep their sample tables. FFmpeg compares the
// index entries of every pair of streams when its input is not a local file,
// so a film with dozens of tracks waits seconds at each start for tracks the
// run never reads.
const MP4KeepTracksInputQuery = "keepTracks"

// mp4MinUnusedTracks is where the wait starts to matter. It grows with the
// number of tracks, so ordinary files are left alone.
const mp4MinUnusedTracks = 8

// keepTracksInput returns input narrowed to the tracks this run can read, or
// input unchanged. The choice is part of the URL, so every range request of one
// run sees the same bytes and a later run makes its own choice.
func keepTracksInput(s runSpec, input string) string {
	if s.LiveInput || s.ArchiveInput || !isMP4Container(s.Info.Container) || !isPreviewLoopback(input) {
		return input
	}
	u, err := url.Parse(input)
	if err != nil || !strings.HasPrefix(u.Path, "/src/") || u.RawQuery != "" {
		return input
	}
	d := s.Decision
	v := s.Info.Video()
	if v == nil {
		return input
	}
	// Only the video this run maps: cover art is listed as video too, but it
	// is not a track of the file.
	wanted := map[int]bool{v.Index: true}
	if a := findStream(s.Info, d.AudioStream, "audio"); a != nil && !s.SilenceAudio {
		wanted[a.Index] = true
	}
	if sub := findStream(s.Info, d.SubtitleStream, "subtitle"); sub != nil && !sub.External {
		wanted[sub.Index] = true
	}
	if sub := matroskaSubtitle(s); sub != nil && !sub.External {
		wanted[sub.Index] = true
	}
	if s.SoftSubtitlePath != "" {
		wanted[s.SoftSubtitleIndex] = true
	}
	for index, path := range s.TextSubtitlePaths {
		if path != "" {
			wanted[index] = true
		}
	}
	var keep []int
	unused := 0
	for _, st := range s.Info.Streams {
		switch {
		case st.External || st.Index < 0:
		case wanted[st.Index]:
			keep = append(keep, st.Index)
		default:
			unused++
		}
	}
	if unused < mp4MinUnusedTracks || len(keep) == 0 {
		return input
	}
	slices.Sort(keep)
	parts := make([]string, len(keep))
	for i, k := range keep {
		parts[i] = strconv.Itoa(k)
	}
	u.RawQuery = MP4KeepTracksInputQuery + "=" + strings.Join(parts, ",")
	return u.String()
}
