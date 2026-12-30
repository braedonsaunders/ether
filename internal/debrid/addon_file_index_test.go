package debrid

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// An add-on counts in torrent order; a provider may list the files in another.
func TestAddonFileIndexNeverChoosesANonVideo(t *testing.T) {
	files := []File{
		{Path: "Film.2024/readme.txt", Size: 100},
		{Path: "Film.2024/Film.2024.1080p.mkv", Size: 4_000_000_000},
		{Path: "Film.2024/Film.2024.2160p.mkv", Size: 9_000_000_000},
	}
	for _, tt := range []struct {
		index      int
		name, want string
	}{
		{0, "Film.2024.1080p", files[1].Path}, // the add-on's name
		{2, "Film.2024.1080p", files[1].Path}, // a shifted number on another video
		{0, "", files[2].Path},                // the ordinary choice
		{7, "", files[2].Path},                // outside the list
		{1, "Unlisted.Name", files[1].Path},   // the number still counts
	} {
		index := tt.index
		got, err := ChooseFile(files, &core.ReleaseTarget{FileIndex: &index, AddonFile: &tt.name})
		if err != nil || got.Path != tt.want {
			t.Errorf("index %d, name %q: got %q, %v; want %q", index, tt.name, got.Path, err, tt.want)
		}
	}
}
