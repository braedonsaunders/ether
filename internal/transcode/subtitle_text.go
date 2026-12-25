package transcode

import (
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/langtag"
	"github.com/braedonsaunders/ether/internal/trackmatch"
)

// TextForImageSubtitle is a text track that can stand in for the image
// subtitle at pos: same language, forced flag and hearing-impaired style,
// embedded before external. An image track is burned into the video for
// most clients, a full transcode; a text track rides beside a remux. -1
// when there is none.
func TextForImageSubtitle(info core.MediaInfo, pos int) int {
	if pos < 0 || pos >= len(info.Streams) {
		return -1
	}
	img := info.Streams[pos]
	if img.Type != "subtitle" || !IsImageSubtitle(img.Codec) || img.Language == "" {
		return -1
	}
	best := -1
	for i, st := range info.Streams {
		if st.Type != "subtitle" || !IsTextSubtitle(st.Codec) || trackmatch.Partial(st) != trackmatch.Partial(img) ||
			trackmatch.SDH(st) != trackmatch.SDH(img) || langtag.Normalize(st.Language) != langtag.Normalize(img.Language) {
			continue
		}
		if st.External && st.ExternalURL == "" {
			continue
		}
		if !st.External {
			return i
		}
		if best < 0 {
			best = i
		}
	}
	return best
}

// TextSubtitleForClient is the subtitle to play for a client when Ether, not the
// viewer, has chosen the one at pos. An image track gives way to its text only when
// the client could not even show it from the original file: burning it into the
// picture would cost a full conversion.
func TextSubtitleForClient(info core.MediaInfo, pos int, caps core.ClientCaps) int {
	text := TextForImageSubtitle(info, pos)
	if text < 0 {
		return pos
	}
	switch ResolveSubtitleDelivery(info.Streams[pos], caps, SubtitleTarget{SourceContainer: info.Container, Container: info.Container, Original: true}) {
	case SubtitleEmbedded, SubtitleImageWindow:
		return pos
	}
	return text
}
