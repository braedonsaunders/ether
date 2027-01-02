package app

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// A tab closed without a stop leaves its play open while the same app starts
// the film again. However the old play ends, and after the new one's conversion
// has moved to the door, the new one goes on.
func TestEndingAnOldPlayKeepsTheNewOne(t *testing.T) {
	for _, c := range []struct {
		name string
		// end ends the play "left"; server 0 is the door.
		end func(f *convertedFilm, timeline func(id, state string))
	}{
		{"its app stops it", func(_ *convertedFilm, timeline func(string, string)) {
			timeline("left", "stopped")
		}},
		{"its stop reaches the other server", func(f *convertedFilm, timeline func(string, string)) {
			f.app.next = 1
			timeline("left", "stopped")
		}},
		{"the owner ends it", func(f *convertedFilm, _ func(string, string)) {
			f.app.next = 0
			f.app.call(http.MethodGet, "/status/sessions/terminate?sessionId=left&reason=enough", "")
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newConvertedFilm(t, pairOptions{})
			f.over(f.stop)
			f.app.header = plexDoorHeader()
			f.app.header.Set("X-Plex-Product", "Plex Web")
			f.app.header.Set("X-Plex-Platform", "Chrome")
			key := f.pair.title.Key.String()
			timeline := func(id, state string) {
				t.Helper()
				f.app.header.Set("X-Plex-Session-Identifier", id)
				f.app.call(http.MethodGet, "/:/timeline?ratingKey="+key+"&key=/library/metadata/"+key+"&time=8000&duration=65000&state="+state+"&X-Plex-Session-Identifier="+id, "")
			}
			open := func(id string) {
				t.Helper()
				f.app.header.Set("X-Plex-Session-Identifier", id)
				query := "?path=/library/metadata/" + key + "&session=" + id + "&mediaIndex=0&partIndex=0&hasMDE=1&directPlay=0&directStream=0&protocol=hls&maxVideoBitrate=2000"
				f.app.next = 0
				f.app.call(http.MethodGet, "/video/:/transcode/universal/decision"+query, "")
				f.segments, f.next = nil, 0
				for playlist := "/video/:/transcode/universal/start.m3u8" + query; len(f.segments) == 0; {
					base, err := url.Parse(playlist)
					if err != nil {
						t.Fatal(err)
					}
					status, list := f.get(playlist)
					if status != http.StatusOK {
						t.Fatalf("playlist: %d %.100s", status, list)
					}
					for line := range strings.SplitSeq(string(list), "\n") {
						line = strings.TrimSpace(line)
						if line == "" || line[0] == '#' {
							continue
						}
						child, err := base.Parse(line)
						if err != nil {
							t.Fatal(err)
						}
						if strings.Contains(string(list), "#EXT-X-STREAM-INF") {
							playlist = child.RequestURI()
							break
						}
						f.segments = append(f.segments, child.RequestURI())
					}
				}
				f.play()
				f.play()
				f.app.next = 0
				timeline(id, "playing")
			}
			open("left")
			t.Logf("left opened: left=%v", f.a.frontends.broker.HasBinding("left"))
			open("again")
			t.Logf("again opened: left=%v again=%v", f.a.frontends.broker.HasBinding("left"), f.a.frontends.broker.HasBinding("again"))
			f.kill()
			f.play()
			f.play()
			f.app.next = 0
			timeline("again", "playing")

			t.Logf("open before the end: left=%v again=%v", f.a.frontends.broker.HasBinding("left"), f.a.frontends.broker.HasBinding("again"))
			f.app.next = 0
			c.end(f, timeline)
			for f.a.frontends.broker.HasBinding("left") {
				time.Sleep(20 * time.Millisecond)
			}
			// The new play goes on: the pieces it has, and a skip.
			f.app.header.Set("X-Plex-Session-Identifier", "again")
			f.play()
			f.at(len(f.segments) - 4)
			if !f.a.frontends.broker.HasBinding("again") {
				t.Fatal("the new play's conversion ended with the old one")
			}
		})
	}
}
