package transcode

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/subtitles"
)

// Karaoke and animated signs repeat one line as many touching events.
func TestMergeRepeatedCues(t *testing.T) {
	s := time.Second
	in := []subtitles.Cue{
		{Start: 0, End: 2 * s, Text: "Shinzou wo sasageyo"},
		{Start: 1 * s, End: 2 * s, Text: "Dedicate your hearts"},
		{Start: 2 * s, End: 3 * s, Text: "Shinzou wo sasageyo"},
		{Start: 2500 * time.Millisecond, End: 4 * s, Text: "Shinzou wo sasageyo"},
		{Start: 6 * s, End: 7 * s, Text: "Shinzou wo sasageyo"},
	}
	got := mergeRepeatedCues(in)
	if len(got) != 3 || got[0].End != 4*s || got[1].Text != "Dedicate your hearts" || got[2].Start != 6*s {
		t.Fatalf("merged %+v", got)
	}
}
