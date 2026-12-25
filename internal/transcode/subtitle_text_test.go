package transcode

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// Ether's own choice of an image subtitle gives way to the same words as text, but
// only for a client that can't show the image itself.
func TestTextSubtitleForClient(t *testing.T) {
	yes := true
	sub := func(language, codec string) core.StreamInfo {
		return core.StreamInfo{Type: "subtitle", Language: language, Codec: codec}
	}
	forced, sdh, external := sub("en", "subrip"), sub("en", "subrip"), sub("en", "subrip")
	forced.Forced, sdh.HearingImpaired = true, &yes
	external.External, external.ExternalURL = true, "https://subtitles.example/1"
	client := func(protocol string, methods ...string) core.ClientCaps {
		profiles := &core.ClientCapabilityProfiles{Subtitles: []core.ClientSubtitleProfile{{Format: "srt", Method: "External"}}}
		for _, m := range methods {
			profiles.Subtitles = append(profiles.Subtitles, core.ClientSubtitleProfile{Format: "pgssub", Method: m})
		}
		return core.ClientCaps{Protocol: core.Protocol(protocol), Profiles: profiles}
	}
	image := sub("en", "hdmv_pgs_subtitle")
	titled := func(language, codec, title string) core.StreamInfo {
		s := sub(language, codec)
		s.Title = title
		return s
	}
	brazil := titled("por", "hdmv_pgs_subtitle", "Portuguese (Brazil)")
	for _, tc := range []struct {
		name    string
		streams []core.StreamInfo
		caps    core.ClientCaps
		want    int
	}{
		{"text beside it", []core.StreamInfo{image, sub("en", "subrip")}, client("jellyfin"), 1},
		{"text from outside", []core.StreamInfo{image, external}, client("jellyfin"), 1},
		{"inside before outside", []core.StreamInfo{image, external, sub("eng", "ass")}, client("emby"), 2},
		{"the client shows images", []core.StreamInfo{image, sub("en", "subrip")}, client("jellyfin", "Embed"), 0},
		{"another language", []core.StreamInfo{image, sub("de", "subrip")}, client("jellyfin"), 0},
		{"only forced text", []core.StreamInfo{image, forced}, client("jellyfin"), 0},
		{"only text for the hard of hearing", []core.StreamInfo{image, sdh}, client("jellyfin"), 0},
		{"no text", []core.StreamInfo{image}, client("jellyfin"), 0},
		{"Portuguese of Portugal for Brazil", []core.StreamInfo{brazil, titled("por", "subrip", "Portuguese (Portugal)")}, client("jellyfin"), 0},
		{"the right Portuguese is the second", []core.StreamInfo{brazil, titled("por", "subrip", "Portuguese (Portugal)"), titled("por", "subrip", "Portuguese (Brazil)")}, client("jellyfin"), 2},
		{"the same one before one without a name", []core.StreamInfo{brazil, sub("por", "subrip"), titled("por", "subrip", "Portuguese (Brazil)")}, client("jellyfin"), 2},
		{"one without a name", []core.StreamInfo{brazil, sub("por", "subrip")}, client("jellyfin"), 1},
		{"simplified Chinese for traditional", []core.StreamInfo{titled("zho", "hdmv_pgs_subtitle", "Chinese (Traditional)"), titled("zho", "subrip", "Chinese (Simplified)")}, client("jellyfin"), 0},
		{"Spanish of Spain for Latin America", []core.StreamInfo{sub("es-419", "hdmv_pgs_subtitle"), sub("es-ES", "subrip")}, client("jellyfin"), 0},
		{"commentary for the dialogue", []core.StreamInfo{sub("eng", "hdmv_pgs_subtitle"), titled("eng", "subrip", "Commentary with the director")}, client("jellyfin"), 0},
		{"commentary for commentary", []core.StreamInfo{titled("eng", "hdmv_pgs_subtitle", "Commentary"), sub("eng", "subrip"), titled("eng", "subrip", "Commentary with the director")}, client("jellyfin"), 2},
		{"text already", []core.StreamInfo{sub("en", "subrip"), sub("en", "ass")}, client("jellyfin"), 0},
	} {
		if got := TextSubtitleForClient(core.MediaInfo{Container: "mkv", Streams: tc.streams}, 0, tc.caps); got != tc.want {
			t.Errorf("%s: stream %d, want %d", tc.name, got, tc.want)
		}
	}
}
