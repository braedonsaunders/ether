package app

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/playback"
)

// Plex for Roku takes a conversion as one continuous stream. The server it
// talks to has no card; another one converts, at the start and after every seek.
func TestRokuStreamIsConvertedByTheOtherServer(t *testing.T) {
	f := newConvertedFilm(t, pairOptions{})
	ctx, db := t.Context(), f.a.db
	query := url.Values{
		"path": {"/library/metadata/" + f.pair.title.Key.String()}, "mediaIndex": {"0"}, "partIndex": {"0"}, "protocol": {"http"},
		"directPlay": {"0"}, "directStream": {"1"}, "hasMDE": {"1"}, "videoQuality": {"100"}, "videoResolution": {"1280x720"}, "maxVideoBitrate": {"4000"}, "session": {"roku"},
	}
	app := &balancedApp{t: t, pair: f.pair, header: http.Header{
		"X-Plex-Token": {"test-owner"}, "X-Plex-Client-Identifier": {"roku"}, "X-Plex-Session-Identifier": {"roku"},
		"X-Plex-Product": {"Plex for Roku"}, "X-Plex-Platform": {"Roku"},
	}}
	ask := func(ctx context.Context, path string, header ...string) *http.Response {
		t.Helper()
		app.next = 0 // everything an app asks reaches the same door
		return app.request(ctx, http.MethodGet, path, "", header...)
	}
	// stream starts the continuous stream at offset seconds and reads its start.
	// The returned end drops the connection, as an app that seeks does. Each
	// stream has to be a new conversion on the server with the card.
	last := map[string]int64{}
	stream := func(offset int) (end func()) {
		t.Helper()
		query.Set("offset", strconv.Itoa(offset))
		resp := ask(ctx, "/video/:/transcode/universal/decision?"+query.Encode())
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("decision at %ds: %d %.200s", offset, resp.StatusCode, body)
		}
		open, cancel := context.WithCancel(ctx)
		resp = ask(open, "/video/:/transcode/universal/start.mkv?"+query.Encode())
		head := make([]byte, 4096)
		if _, err := io.ReadFull(resp.Body, head); err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("stream at %ds: %d %v %.200s", offset, resp.StatusCode, err, head)
		}
		var session, node string
		var generation int64
		rows, err := db.QueryContext(ctx, `SELECT session,node,generation FROM placement_sessions WHERE retired=0`)
		if err != nil {
			t.Fatal(err)
		}
		var all []string
		converted := false
		for rows.Next() {
			if err := rows.Scan(&session, &node, &generation); err != nil {
				t.Fatal(err)
			}
			all = append(all, session+" on "+node)
			if session != f.session && node == f.converter && generation > last[session] {
				converted, last[session] = true, generation
			}
		}
		rows.Close()
		if !converted {
			t.Fatalf("at %ds the stream is not converted by %s: %v", offset, f.converter, all)
		}
		return func() { cancel(); resp.Body.Close() }
	}
	end := stream(0)
	// A seek is one film going on: nobody else hears of an end or a new start,
	// and it stays the one play, under its start time, in Activity.
	film := func() *core.PlaySession {
		t.Helper()
		var found []*core.PlaySession
		for _, ps := range f.a.playback.ActivitySessions() {
			if ps.Client.ClientID == "roku" {
				found = append(found, ps)
			}
		}
		if len(found) != 1 {
			t.Fatalf("Activity shows %d rows for the Roku", len(found))
		}
		return found[0]
	}
	first := film()
	viewer, err := f.a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	timeline := func(state string, ms int) {
		t.Helper()
		resp := ask(ctx, fmt.Sprintf("/:/timeline?ratingKey=%s&state=%s&time=%d&duration=65000", f.pair.title.Key, state, ms))
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("timeline %s at %dms: %d", state, ms, resp.StatusCode)
		}
	}
	// What the server has written down about how far the viewer is.
	position := func() time.Duration {
		t.Helper()
		if err := f.a.state.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		status, err := f.a.state.Get(ctx, viewer.ID, f.pair.title.Key)
		if err != nil {
			t.Fatal(err)
		}
		return status.ViewOffset
	}
	rows := func() int {
		t.Helper()
		history, err := f.a.stats.History(ctx, time.Time{}, time.Now().Add(time.Hour), viewer.ID, 100)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, play := range history {
			if play.ClientProtocol == "plex" {
				n++
			}
		}
		return n
	}
	timeline("playing", 20000)
	before, lines := position(), rows()
	var heard sync.Map
	quiet := f.a.playback.Subscribe(func(ev playback.Event) {
		if ev.Session != nil && ev.Session.Client.ClientID == "roku" && (ev.Kind == "start" || ev.Kind == "stop") {
			heard.Store(ev.Kind+" "+ev.Session.ID+" moved="+strconv.FormatBool(ev.Moved), true)
		}
	})
	for _, offset := range []int{30, 10, 45} {
		end()
		end = stream(offset)
		if now := film(); now.ID != first.ID || !now.StartedAt.Equal(first.StartedAt) {
			t.Errorf("after the seek to %ds Activity shows play %s from %v, want %s from %v", offset, now.ID, now.StartedAt, first.ID, first.StartedAt)
		}
	}
	if now, n := position(), rows(); now != before || n != lines {
		t.Errorf("the seeks wrote watch state %v and %d history lines, before them %v and %d", now, n, before, lines)
	}
	quiet()
	heard.Range(func(what, _ any) bool {
		t.Errorf("a seek was announced: %s", what)
		return true
	})
	timeline("playing", 50000)
	timeline("stopped", 50000)
	if n := rows(); n != 1 {
		t.Errorf("%d history lines for one film with three seeks", n)
	}
	// The stop ended the play; the film is asked for again.
	end()
	end = stream(5)
	// The owner's Roku also asks for a byte range of the running stream and then
	// starts it again, as ether-2 logged it: the same answer as from one server.
	ranged := ask(ctx, "/video/:/transcode/universal/start.mkv?"+query.Encode(), "Range", "bytes=606-")
	ranged.Body.Close()
	if ranged.StatusCode != http.StatusRequestedRangeNotSatisfiable && ranged.StatusCode != http.StatusPartialContent {
		t.Fatalf("byte range of the running stream: %d", ranged.StatusCode)
	}
	again := ask(ctx, "/video/:/transcode/universal/start.mkv?"+query.Encode())
	if _, err := io.ReadFull(again.Body, make([]byte, 4096)); err != nil || again.StatusCode != http.StatusOK {
		t.Fatalf("start again: %d %v", again.StatusCode, err)
	}
	again.Body.Close()
	// A Roku also stops the transcode and starts again in the same moment.
	end()
	if resp := ask(ctx, "/video/:/transcode/universal/stop?session=roku"); resp.StatusCode != http.StatusOK {
		t.Fatalf("stop: %d", resp.StatusCode)
	} else {
		resp.Body.Close()
	}
	end = stream(20)
	end()
}
