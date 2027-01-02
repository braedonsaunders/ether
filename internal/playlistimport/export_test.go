package playlistimport

import (
	"strings"
	"testing"
)

func TestExportFormats(t *testing.T) {
	const track = `{
      "artist": "Mock Meadow",
      "album": "Night Walk in a Model City",
      "track": "A Station in the Rain",
      "uri": "spotify:track:0000000000000000000000"
    }`
	data := `{"tracks":[` + strings.Repeat(track+",\n", 4999) + track + `],"albums":[{"artist":"Mock Meadow","album":"Day"}],"artists":[{"name":"Mock Meadow"}]}`
	rows, err := Export("json", "YourLibrary", data)
	if err != nil || len(rows) != 1 || len(rows[0].Tracks) != 5002 || rows[0].Tracks[5000].Kind != "album" || rows[0].Tracks[5001].Kind != "artist" {
		t.Fatal(err)
	}
	t.Logf("5000 synthetic songs plus an artist and album: %d bytes", len(data))
	for _, tt := range []struct{ name, csv, title, playlist string }{
		{"music-library-songs", "\ufeffVideo ID,Song Title,Album Title,Artist Name\r\nid1,\"Song, 1\",Glass,Demo", "Song, 1", ""},
		{"Skies", "Video ID,Time Added\nid42,2020", "id42", "Skies"},
		{"Many", "Playlist ID,Playlist Title\n1,Window\n\nVideo ID,Video Title,Artist Name\n2,Song,Demo", "Song", "Window"},
	} {
		groups, err := Export("csv", tt.name, tt.csv)
		if err != nil || len(groups) != 1 || groups[0].Playlist != tt.playlist || groups[0].Tracks[0].Title != tt.title {
			t.Fatalf("%+v %v", groups, err)
		}
	}
}

func TestExportReview(t *testing.T) {
	for _, title := range []string{"Title", "Song Title"} {
		text := "Video ID," + title + ",Artist Name\n123,Demo,Example"
		groups, err := Export("csv", "Skies", text)
		src, e := ParseSource("csv", text)
		if err != nil || e != nil || len(groups) != 0 || len(src.Tracks) != 1 {
			t.Fatalf("ambiguous CSV %v %v", err, e)
		}
	}
	groups, err := Export("csv", "Songs", "Playlist ID,Playlist Title\n1,Liked Songs\nVideo ID,Title,Artist\n2,Day,Demo")
	if err != nil || len(groups) != 1 || groups[0].Playlist != "Liked Songs" {
		t.Fatal(groups, err)
	}
}
