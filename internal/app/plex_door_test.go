package app

import (
	"encoding/json"
	"html"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterplayback/playstate"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func plexDoorPlay(app *balancedApp, hls bool) (id, file, playlist string, stop func()) {
	t := app.t
	t.Helper()
	id = "plex-door"
	key := app.pair.title.Key.String()
	app.header = plexDoorHeader()
	query := "?path=/library/metadata/" + key + "&session=" + id + "&mediaIndex=0&partIndex=0&hasMDE=1"
	dash := os.Getenv("ETHER_TEST_PLEX_MODE") == "dash"
	if dash {
		app.header.Set("X-Plex-Product", "Plex Web")
		query += "&directPlay=0&directStream=0&protocol=dash&maxVideoBitrate=350"
	} else if hls {
		query += "&directPlay=0&directStream=0&protocol=hls&maxVideoBitrate=350"
	} else {
		query += "&directPlay=1&directStream=1&protocol=http"
	}
	if os.Getenv("ETHER_TEST_DOOR_REMOTE") != "" {
		query = strings.Replace(query, "maxVideoBitrate=350", "maxVideoBitrate=3000", 1)
	}
	raw := app.call("GET", "/video/:/transcode/universal/decision"+query, "")
	if dash {
		playlist = "/video/:/transcode/universal/start.mpd" + query
	} else if hls {
		playlist = "/video/:/transcode/universal/start.m3u8" + query
	} else {
		var page struct {
			MediaContainer struct {
				Metadata []struct {
					Media []struct{ Part []struct{ Key string } }
				}
			}
		}
		if json.Unmarshal(raw, &page) != nil || len(page.MediaContainer.Metadata) == 0 || len(page.MediaContainer.Metadata[0].Media) == 0 || len(page.MediaContainer.Metadata[0].Media[0].Part) == 0 {
			t.Fatalf("no part in decision %.300s", raw)
		}
		file = page.MediaContainer.Metadata[0].Media[0].Part[0].Key
	}
	stop = func() {
		timeline := "/:/timeline?ratingKey=" + key + "&key=/library/metadata/" + key + "&time=15000&duration=65000&session=" + id + "&state="
		app.call("GET", timeline+"playing", "")
		if hls {
			app.call("GET", "/video/:/transcode/universal/stop?session="+id, "")
		}
		app.call("GET", timeline+"stopped", "")
	}
	return
}

func TestPlexDoorLoss(t *testing.T) {
	t.Setenv("ETHER_TEST_DOOR_APP", "plex")
	for _, mode := range []string{"report", "restart", "progressive", "remote-restart", "split", "remote", "drain", "part", "hls", "read", "dash", "stop"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("ETHER_TEST_PLEX_MODE", strings.TrimPrefix(mode, "remote-"))
			if strings.HasPrefix(mode, "remote") {
				t.Setenv("ETHER_TEST_DOOR_REMOTE", "1")
			}
			if mode == "dash" {
				// The player keeps the lost door's init, so the two encode apart.
				t.Setenv("ETHER_TEST_DOOR_FFMPEG", otherEncoder(t))
			}
			if mode == "drain" {
				t.Setenv("ETHER_TEST_DOOR_DRAIN", "1")
			}
			if mode == "part" {
				t.Setenv("ETHER_TEST_DOOR_FILE", "1")
			}
			TestJellyfinDoorLoss(t)
		})
	}
}

func plexDoorHeader() http.Header {
	return http.Header{"X-Plex-Token": {"test-owner"}, "X-Plex-Client-Identifier": {"tv"}, "X-Plex-Session-Identifier": {"player"}, "X-Plex-Product": {"Plex for Apple TV"}, "Accept": {"application/json"}}
}

func plexDoorQuery(app *balancedApp, delivery string) string {
	return "?path=/library/metadata/" + app.pair.title.Key.String() + "&session=plex-door&mediaIndex=0&partIndex=0&hasMDE=1&directPlay=0&" + delivery
}

// plexDoorCopy starts the play as a copied HLS stream, or with a remote worker
// as a converted one, and reads its first piece.
func plexDoorCopy(app *balancedApp) {
	app.header = plexDoorHeader()
	delivery := "directStream=1&protocol=hls"
	if os.Getenv("ETHER_TEST_DOOR_REMOTE") != "" {
		delivery = "directStream=0&protocol=hls&maxVideoBitrate=2000"
	}
	query := plexDoorQuery(app, delivery)
	app.call("GET", "/video/:/transcode/universal/decision"+query, "")
	_, segments := doorHLS(app, "/video/:/transcode/universal/start.m3u8"+query)
	if len(segments) == 0 {
		app.t.Fatal("no copied segments")
	}
	app.call("GET", segments[0], "")
}

// A progressive start on another server is the play from then on, and it
// goes on at a third request after that server dies.
func plexProgressiveRestart(app *balancedApp, b *App, first, other, kill func()) {
	t := app.t
	t.Helper()
	lookup := func() playstate.PlayRecord {
		t.Helper()
		p, err := b.playStore().Lookup(t.Context(), "plex", "plex-door")
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	first()
	plexDoorCopy(app)
	opened := lookup()
	other()
	query := plexDoorQuery(app, "directStream=0&protocol=http&maxVideoBitrate=350")
	app.call("GET", "/video/:/transcode/universal/decision"+query, "")
	if len(app.call("GET", "/video/:/transcode/universal/start"+query, "")) == 0 {
		t.Fatal("no progressive media")
	}
	if p := lookup(); p.Node == b.cluster.Self().ID || p.Epoch != opened.Epoch+1 {
		t.Fatalf("progressive start did not replace the record: epoch %d after %d", p.Epoch, opened.Epoch)
	}
	until(t, "first server lets go", func() bool { _, ok := b.frontends.broker.PlexSessionSource("plex-door"); return !ok })
	kill()
	first()
	if len(app.call("GET", "/video/:/transcode/universal/start"+query, "")) == 0 {
		t.Fatal("no progressive media after the loss")
	}
	if p := lookup(); p.Node != b.cluster.Self().ID {
		t.Fatal("the surviving server did not take the play")
	}
}

// plexDoorReport sends a timeline to the server that does not hold the play.
// It neither fails nor resumes anything there.
func plexDoorReport(app *balancedApp, b *App, id, owner string) {
	t := app.t
	t.Helper()
	ctx := t.Context()
	before, err := b.playStore().Lookup(ctx, "plex", id)
	if err != nil {
		t.Fatal(err)
	}
	key := app.pair.title.Key.String()
	app.call("GET", "/:/timeline?ratingKey="+key+"&key=/library/metadata/"+key+"&time=10000&duration=65000&session="+id+"&state=paused", "")
	viewer, err := b.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	access := frontend.SessionAccess{Viewer: viewer, Protocol: "plex", Device: core.Device{ID: "tv"}}
	if err := b.frontends.broker.Report(frontend.ByViewer(ctx), access, id, frontend.Timeline{State: "paused", Position: 10 * time.Second, Duration: 65 * time.Second}); err != nil {
		t.Fatalf("timeline to the other server, owner %s: %v", owner, err)
	}
	after, err := b.playStore().Lookup(ctx, "plex", id)
	if err != nil {
		t.Fatal(err)
	}
	if _, resumed := b.frontends.broker.PlexSessionSource(id); resumed || after.Node != before.Node || after.Epoch != before.Epoch {
		t.Fatalf("a timeline resumed the play, owner %s", owner)
	}
}

func plexDASH(app *balancedApp, playlist string) ([]byte, []string) {
	t := app.t
	raw := app.call("GET", playlist, "")
	base, _ := url.Parse(playlist)
	piece := func(attr string, n int) string {
		m := regexp.MustCompile(attr + `="([^"]+)"`).FindSubmatch(raw)
		if m == nil {
			t.Fatalf("missing DASH %s", attr)
		}
		u, err := base.Parse(strings.NewReplacer("$RepresentationID$", "0", "$Number$", strconv.Itoa(n)).Replace(html.UnescapeString(string(m[1]))))
		if err != nil {
			t.Fatal(err)
		}
		return u.RequestURI()
	}
	var segments []string
	for i := 0; i < 6; i++ {
		segments = append(segments, piece("media", i))
	}
	return app.call("GET", piece("initialization", 0), ""), segments
}

func plexActivityKey(app *balancedApp, id string) int {
	t := app.t
	t.Helper()
	key := app.pair.title.Key.String()
	app.call("GET", "/:/timeline?ratingKey="+key+"&key=/library/metadata/"+key+"&time=10000&duration=65000&session="+id+"&state=playing", "")
	raw := app.call("GET", "/status/sessions", "")
	var page struct {
		MediaContainer struct{ Metadata []struct{ SessionKey string } }
	}
	if json.Unmarshal(raw, &page) != nil || len(page.MediaContainer.Metadata) != 1 {
		t.Fatalf("expected a single Plex session, got %d", len(page.MediaContainer.Metadata))
	}
	n, err := strconv.Atoi(page.MediaContainer.Metadata[0].SessionKey)
	if err != nil || n <= 0 {
		t.Fatal("invalid Plex session key")
	}
	return n
}
