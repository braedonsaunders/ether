package stream

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/archive"
)

func TestRARVideoCountTellsTitleWordsFromSamples(t *testing.T) {
	const gb = int64(1) << 30
	for _, tc := range []struct {
		name  string
		files []archive.RARFile
		want  int
	}{
		{"leading Sample is a sample next to the feature", []archive.RARFile{
			{Name: "Movie.2024.mkv", UnpackedSize: 8 * gb},
			{Name: "Sample.Movie.2024.mkv", UnpackedSize: 60 << 20},
		}, 1},
		{"a lone Proof title is the feature", []archive.RARFile{
			{Name: "Proof.2005.mkv", UnpackedSize: 8 * gb},
		}, 1},
	} {
		if got := rarVideoFileCount(tc.files); got != tc.want {
			t.Errorf("%s: rarVideoFileCount = %d, want %d", tc.name, got, tc.want)
		}
	}
}
