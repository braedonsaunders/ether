package transcode

import (
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/langtag"
	"github.com/braedonsaunders/ether/internal/trackmatch"
)

// TextForImageSubtitle is a text track that can stand in for the image subtitle at
// pos: the same language, forced and hard-of-hearing marks, and no commentary for
// a dialogue. The title counts too, it often names the variant: Brazilian and
// European Portuguese, or two Chinese scripts, are never exchanged. When one of the
// two names no variant they match, but a text of the very same one comes first,
// then an embedded one. An image track is burned into the video for most clients,
// a full transcode; a text track rides beside a remux. -1 when there is none.
func TextForImageSubtitle(info core.MediaInfo, pos int) int {
	if pos < 0 || pos >= len(info.Streams) {
		return -1
	}
	img := info.Streams[pos]
	if img.Type != "subtitle" || !IsImageSubtitle(img.Codec) {
		return -1
	}
	image := trackmatch.Describe(img)
	best, bestScore := -1, 0
	for i, st := range info.Streams {
		if st.Type != "subtitle" || !IsTextSubtitle(st.Codec) || st.External && st.ExternalURL == "" {
			continue
		}
		text := trackmatch.Describe(st)
		if text.Partial != image.Partial || text.SDH != image.SDH || text.Role != image.Role {
			continue
		}
		rank := langtag.MatchRank(image.Language(), text.Language())
		if rank <= langtag.RankRegionalVariant { // both name one, and not the same
			continue
		}
		score := 2 * rank
		if !st.External {
			score++
		}
		if score > bestScore {
			best, bestScore = i, score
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
