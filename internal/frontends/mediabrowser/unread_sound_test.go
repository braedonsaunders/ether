package mediabrowser

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// A page can know the copy that Play takes before anybody has read the file. Its sound
// is shown as on a page that knows nothing: one track without a language. Without a
// track an app says that the film has no sound.
func TestUnreadCopyKeepsOneSoundTrack(t *testing.T) {
	video := frontend.StreamInfo{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080}
	english := frontend.StreamInfo{Index: 1, Type: "audio", Codec: "dts", Channels: 6, Language: "en", Default: true}
	for name, tc := range map[string]struct {
		streams []frontend.StreamInfo
		codec   string
	}{
		"nothing known of the copy": {[]frontend.StreamInfo{video, {Index: 1, Type: "audio", Codec: "eac3", Channels: 6, Default: true}}, "eac3"},
		"the name says nothing":     {[]frontend.StreamInfo{video}, ""},
		"the name says a language":  {[]frontend.StreamInfo{video, english}, "dts"},
		"the name says two": {[]frontend.StreamInfo{video, {Index: 1, Type: "audio", Codec: "dts", Language: "fr"},
			{Index: 2, Type: "audio", Codec: "dts", Language: "en", Default: true}}, "dts"},
	} {
		for _, protocol := range []frontend.Protocol{"jellyfin", "emby"} {
			i := &instance{protocol: protocol}
			source := i.mediaSourceDTO("item", frontend.MediaInfo{Container: "mkv", Estimated: true, Streams: tc.streams})
			var sound []map[string]any
			for _, raw := range source["MediaStreams"].([]any) {
				if stream := raw.(map[string]any); stream["Type"] == "Audio" {
					sound = append(sound, stream)
				}
			}
			if len(sound) != 1 {
				t.Errorf("%s, %s: %d sound tracks", protocol, name, len(sound))
				continue
			}
			language, _ := sound[0]["Language"].(string)
			codec, _ := sound[0]["Codec"].(string)
			if language != "" && language != "und" || codec != tc.codec || sound[0]["Index"] != 1 || sound[0]["IsDefault"] != true {
				t.Errorf("%s, %s: %v", protocol, name, sound[0])
			}
		}
	}
	// What was read is shown as it is, also a film without sound.
	if got := publishedMediaStreams(frontend.MediaInfo{Streams: []frontend.StreamInfo{video}}); len(got) != 1 {
		t.Errorf("a silent film got %d streams", len(got))
	}
	if got := publishedMediaStreams(frontend.MediaInfo{Streams: []frontend.StreamInfo{video, english}}); len(got) != 2 || got[1].Language != "en" {
		t.Errorf("the tracks of a file that was read: %v", got)
	}
}
