package debrid

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// The check of a copy and Play choose the file by the same function.
func TestTheOnlyFileIsTakenWithAMarkBehindItsNumber(t *testing.T) {
	target := &core.ReleaseTarget{Season: 3, Episode: 2, EpisodeTitle: "The Long Table", PackTitles: []string{"Spoon Parade"}}
	for _, mark := range []string{"FLEMISH", "HLG", "SUBFRENCH", "VOSTFR", "BASQUE", "WELSH"} {
		name := "Spoon.Parade.S03E02." + mark + ".1080p.WEB.h264-QUAY.mkv"
		if file, err := ChooseFile([]File{{ID: "1", Path: name, Size: 2 << 30}}, target); err != nil || file.Path != name {
			t.Errorf("%s: %q, %v", mark, file.Path, err)
		}
	}
	if file, err := ChooseFile([]File{{ID: "1", Path: "Spoon.Parade.S03E02.The.Short.Chair.1080p.WEB.h264-QUAY.mkv", Size: 2 << 30}}, target); err == nil {
		t.Errorf("another episode's file is taken: %q", file.Path)
	}
}
