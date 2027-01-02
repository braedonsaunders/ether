package app

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

// An app names a subtitle by the id the server that listed the film gave it. The
// next request can reach a server that has not listed the film, after a balancer
// or a server's loss, and the choice holds there too.
func TestPlexSubtitleChoiceOnAServerThatHasNotListedTheFilm(t *testing.T) {
	text := filepath.Join(t.TempDir(), "one.srt")
	if err := os.WriteFile(text, []byte("1\n00:00:01,000 --> 00:00:04,000\nOne\n\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	type part struct {
		ID     json.Number
		Stream []struct {
			ID         json.Number
			StreamType int
			Selected   bool
		}
	}
	// start lists the film on the first server only.
	start := func(t *testing.T) (app *balancedApp, film string, listed part, subtitle json.Number) {
		p := newServerPairWith(t, pairOptions{tracks: []string{text}})
		header := plexDoorHeader()
		header.Set("X-Plex-Product", "Plex Web")
		app = &balancedApp{t: t, pair: p, header: header}
		film = "/library/metadata/" + p.title.Key.String()
		// The film was opened there before, which is what reads its tracks.
		plexPart[part](app, 0, "/video/:/transcode/universal/decision?path="+film+"&session=seen&mediaIndex=0&partIndex=0&hasMDE=1&directPlay=0&directStream=1&protocol=hls")
		listed = plexPart[part](app, 0, film)
		for _, stream := range listed.Stream {
			if stream.StreamType == 3 {
				subtitle = stream.ID
			}
		}
		if subtitle == "" {
			t.Fatalf("no subtitle: %+v", listed)
		}
		return app, film, listed, subtitle
	}
	selected := func(t *testing.T, got part, subtitle json.Number) {
		t.Helper()
		for _, stream := range got.Stream {
			if stream.ID == subtitle && stream.Selected {
				return
			}
		}
		t.Fatalf("subtitle %s is not selected: %+v", subtitle, got.Stream)
	}
	t.Run("chosen for the part", func(t *testing.T) {
		app, film, listed, subtitle := start(t)
		app.next = 1
		app.call(http.MethodPut, "/library/parts/"+listed.ID.String()+"?allParts=1&subtitleStreamID="+subtitle.String(), "")
		selected(t, plexPart[part](app, 1, film), subtitle)
	})
	t.Run("named by a decision", func(t *testing.T) {
		app, film, _, subtitle := start(t)
		got := plexPart[part](app, 1, "/video/:/transcode/universal/decision?path="+film+"&session=web&mediaIndex=0&partIndex=0&hasMDE=1&directPlay=0&directStream=1&protocol=hls&subtitles=auto&maxVideoBitrate=2000&subtitleStreamID="+subtitle.String())
		selected(t, got, subtitle)
	})
}

// plexPart is the first part an answer of one server lists.
func plexPart[T any](app *balancedApp, server int, path string) (part T) {
	t := app.t
	t.Helper()
	app.next = server
	var page struct {
		MediaContainer struct {
			Metadata []struct {
				Media []struct{ Part []T }
			}
		}
	}
	raw := app.call(http.MethodGet, path, "")
	if err := json.Unmarshal(raw, &page); err != nil || len(page.MediaContainer.Metadata) == 0 || len(page.MediaContainer.Metadata[0].Media) == 0 || len(page.MediaContainer.Metadata[0].Media[0].Part) == 0 {
		t.Fatalf("%s: no part: %v %.300s", path, err, raw)
	}
	return page.MediaContainer.Metadata[0].Media[0].Part[0]
}
