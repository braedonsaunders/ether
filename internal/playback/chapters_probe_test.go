package playback

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A probe that read a file's chapter facts reports them, with or without
// chapters; one that has not read them yet (MKV chapters come later from
// the trailer) and an estimate report nothing.
func TestReleaseProbeReportsChapterFacts(t *testing.T) {
	type seen struct {
		name        string
		hasChapters bool
	}
	var got []seen
	m := &Manager{deps: Deps{OnChaptersProbed: func(rel core.Release, hasChapters bool) {
		got = append(got, seen{rel.Name, hasChapters})
	}}}
	info := func(probed bool, chapters ...core.Chapter) core.MediaInfo {
		return core.MediaInfo{
			Container:      "mkv",
			Duration:       45 * time.Minute,
			Size:           2 << 30,
			Streams:        []core.StreamInfo{{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080}, {Index: 1, Type: "audio", Codec: "eac3", Channels: 6}},
			Chapters:       chapters,
			ChaptersProbed: probed,
		}
	}
	rel := func(name string) core.Release {
		return core.Release{ID: name, Name: name, Info: core.ReleaseInfo{Group: "GRP"}}
	}
	m.noteReleaseProbeMemory(rel("with"), nil, info(true, core.Chapter{ID: 1, Start: 0, End: time.Minute}, core.Chapter{ID: 2, Start: time.Minute, End: 2 * time.Minute}))
	m.noteReleaseProbeMemory(rel("without"), nil, info(true))
	m.noteReleaseProbeMemory(rel("unread"), nil, info(false))
	estimated := info(true)
	estimated.Estimated = true
	m.noteReleaseProbeMemory(rel("estimated"), nil, estimated)

	want := []seen{{"with", true}, {"without", false}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("reported %v, want %v", got, want)
	}
}
