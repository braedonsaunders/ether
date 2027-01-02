package livetv

import (
	"fmt"
	"strings"
	"testing"
)

func TestTidyMajoritySelection(t *testing.T) {
	s := testService(t, Options{})
	var playlist strings.Builder
	playlist.WriteString("#EXTM3U\n")
	for i := 1; i <= 401; i++ {
		prefix := ""
		if i <= 200 || i == 401 {
			prefix = "HD "
		}
		fmt.Fprintf(&playlist, "#EXTINF:-1 tvg-id=\"%d\",%sStation %d\nhttps://owner.invalid/%d\n", i, prefix, i, i)
	}
	if _, err := s.ImportSource(t.Context(), Source{ID: "local", Name: "Local", Playlist: playlist.String()}); err != nil {
		t.Fatal(err)
	}
	req := tidyRequest{Action: "clean", All: true, Limit: 100}
	page := tidyCall(t, s, "preview", req, 200)
	if page.Total != 0 {
		t.Fatal(page.Total)
	}
	cs, err := s.Channels(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	req.Exclude = []string{cs[400].ID}
	if got := tidyCall(t, s, "preview", req, 200); got.Changed != 0 {
		t.Fatal(got)
	}
}
