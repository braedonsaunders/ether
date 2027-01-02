package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/clusterplayback/playstate"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/identity"
)

func TestPlayTakeoverFences(t *testing.T) {
	pair := newServerPair(t)
	ctx := t.Context()
	a, b := pair.apps[0], pair.apps[1]
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	until(t, "capable peer", func() bool { _, _ = a.cluster.Nodes(ctx); return a.plays.Enabled() })
	p, err := a.plays.Save(ctx, playstate.PlayRecord{ID: "renew", Kind: "live", Viewer: pair.owner, Device: "tv", Payload: json.RawMessage(`{}`)})
	check(err)
	_, err = a.db.ExecContext(ctx, "UPDATE clusterplayback_plays SET deadline=1,expires=? WHERE session=?", time.Now().Add(5*time.Second).UnixMilli(), p.ID)
	check(err)
	until(t, "missed lease and expiry renewed", func() bool {
		q, e := a.plays.Lookup(ctx, p.Kind, p.ID)
		return e == nil && q.Epoch == p.Epoch && time.Until(q.Expires) > 9*time.Minute && a.plays.Current(ctx, p)
	})
	check(a.plays.Yield(ctx, p))
	next, err := b.plays.Lookup(ctx, p.Kind, p.ID)
	check(err)
	next, err = b.plays.Claim(ctx, next)
	check(err)
	until(t, "former owner fenced", func() bool { return !a.plays.Readable(ctx, p) })
	if _, e := a.plays.Save(ctx, p); !errors.Is(e, playstate.ErrDenied) {
		t.Fatalf("stale save %v", e)
	}
	next, err = b.plays.Save(ctx, next)
	check(err)
	wrong := p
	wrong.Device = "other"
	if e := a.plays.Stop(ctx, wrong); !errors.Is(e, playstate.ErrDenied) {
		t.Fatalf("wrong device %v", e)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if e := b.plays.Stop(canceled, next); e == nil {
		t.Fatal("ignored failed stop")
	}
	check(a.plays.Stop(ctx, p))
	if _, e := b.plays.Lookup(ctx, p.Kind, p.ID); !errors.Is(e, core.ErrNotFound) {
		t.Fatalf("stop lost to claim or save %v", e)
	}
	// A Plex app may start a new decision with the same transcode id.
	first := playstate.PlayRecord{ID: "repeat", Kind: "plex", Viewer: pair.owner, Device: "tv", Alias: "first", Payload: json.RawMessage(`{}`)}
	old, err := a.plays.Save(ctx, first)
	check(err)
	check(a.plays.Stop(ctx, old))
	stale := first
	stale.Age = time.Minute
	if _, err = a.plays.Save(ctx, stale); !errors.Is(err, playstate.ErrDenied) {
		t.Fatal("resurrected stopped opening")
	}
	first.Alias = "second"
	reopened, err := a.plays.Save(ctx, first)
	check(err)
	if reopened.Epoch <= old.Epoch {
		t.Fatal("reused epoch")
	}
	if err = a.plays.Stop(ctx, old); !errors.Is(err, playstate.ErrDenied) {
		t.Fatal("late Stop closed newer opening")
	}
	check(a.plays.Stop(ctx, reopened))
	// Openings count in the order they began, not the order they are saved,
	// also when the holder is the one that opens again.
	given := playstate.PlayRecord{ID: "race", Kind: "plex", Viewer: pair.owner, Device: "tv", Alias: "opened", Age: time.Minute, Payload: json.RawMessage(`{}`)}
	held, err := b.plays.Save(ctx, given)
	check(err)
	held.Alias, held.Age = "retry", time.Second
	held, err = b.plays.Save(ctx, held)
	check(err)
	given.Alias, given.Age = "given-up", 30*time.Second
	if _, err = a.plays.Save(ctx, given); !errors.Is(err, playstate.ErrDenied) {
		t.Fatalf("a given-up opening replaced a newer one: %v", err)
	}
	given.Alias, given.Age = "next", 0
	next, err = a.plays.Save(ctx, given)
	check(err)
	if next.Epoch != held.Epoch+1 {
		t.Fatalf("epoch %d after %d", next.Epoch, held.Epoch)
	}
	_, err = a.db.ExecContext(ctx, "UPDATE clusterplayback_plays SET expires=1 WHERE session=?", p.ID)
	check(err)
	until(t, "leader swept expired tombstone", func() bool {
		for _, app := range pair.apps {
			if e := app.plays.Sweep(ctx); e != nil {
				return false
			}
		}
		var n int
		return a.db.QueryRowContext(ctx, "SELECT count(*) FROM clusterplayback_plays WHERE session=?", p.ID).Scan(&n) == nil && n == 0
	})
}

func TestFilmListingFailedRestoreAndStop(t *testing.T) {
	pair := newServerPair(t)
	a, b := pair.apps[0], pair.apps[1]
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	until(t, "capable peer", func() bool { _, _ = a.cluster.Nodes(ctx); return a.plays.Enabled() })
	client, id, path := openDoorFilm(t, pair)
	client.call("GET", path, "")
	p, err := a.plays.Lookup(ctx, "jellyfin", id)
	check(err)
	var data map[string]json.RawMessage
	check(json.Unmarshal(p.Payload, &data))
	data["Revision"] = json.RawMessage(`"unavailable"`)
	p.Payload, err = json.Marshal(data)
	check(err)
	p, err = a.plays.Save(ctx, p)
	check(err)
	check(a.plays.Yield(ctx, p))
	v, err := b.users.Owner(ctx)
	check(err)
	access := frontend.SessionAccess{Protocol: "jellyfin", Device: frontend.Device{ID: "tv"}, Viewer: v, Item: pair.title.Key}
	broker := b.frontends.broker
	_, err = broker.Sessions(ctx, access)
	check(err)
	q, err := b.plays.Lookup(ctx, p.Kind, id)
	check(err)
	if q.Epoch != p.Epoch || len(b.playback.Sessions()) != 0 {
		t.Fatal("listing reopened source")
	}
	if _, err = broker.StreamDecision(ctx, access, id); err == nil {
		t.Fatal("reopened wrong revision")
	}
	q, err = b.plays.Lookup(ctx, p.Kind, id)
	check(err)
	if q.Epoch != p.Epoch+1 || !b.plays.Owns(q) {
		t.Fatal("restore did not claim")
	}
	var deadline int64
	check(a.db.QueryRowContext(ctx, "SELECT deadline FROM clusterplayback_plays WHERE session=?", id).Scan(&deadline))
	if deadline != 0 {
		t.Fatal("failed restore retained claim")
	}
	wrong := access
	wrong.Device.ID = "other"
	if err = broker.Stop(frontend.ByViewer(ctx), wrong, id); !errors.Is(err, core.ErrUnauthorized) {
		t.Fatalf("bad stop %v", err)
	}
	check(broker.Report(frontend.ByViewer(ctx), access, id, frontend.Timeline{State: "stopped", Position: 8 * time.Second, Duration: 65 * time.Second}))
	var epoch int64
	var stopped int
	check(a.db.QueryRowContext(ctx, "SELECT epoch,stopped FROM clusterplayback_plays WHERE session=?", id).Scan(&epoch, &stopped))
	if epoch != q.Epoch || stopped != 1 {
		t.Fatalf("Stop reopened source or failed: epoch=%d stopped=%d", epoch, stopped)
	}
}

// An app that moved to another server is quiet on the one it left. That
// server's clean-up is not the viewer's Stop; on the server that has the play,
// it is.
func TestQuietAppCannotStopAMovedFilm(t *testing.T) {
	pair := newServerPair(t)
	a, b := pair.apps[0], pair.apps[1]
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	until(t, "capable peer", func() bool { _, _ = a.cluster.Nodes(ctx); return a.plays.Enabled() })
	client, id, path := openDoorFilm(t, pair)
	client.call("GET", path, "")
	record, err := a.plays.Lookup(ctx, "jellyfin", id)
	check(err)
	a.plays.BeginDrain() // as a closing server does before it gives plays up
	_, err = a.plays.Release(ctx)
	check(err)
	v, err := b.users.Owner(ctx)
	check(err)
	access := frontend.SessionAccess{Protocol: "jellyfin", Device: frontend.Device{ID: "tv"}, Viewer: v}
	quiet := func(app *App) error {
		return app.frontends.broker.Stop(frontend.AppQuiet(ctx), access, id)
	}
	moved := func(app *App) {
		t.Helper()
		if err := quiet(app); !errors.Is(err, frontend.ErrPlayMoved) {
			t.Fatalf("quiet app on the server it left: %v", err)
		}
		if _, err := b.plays.Lookup(ctx, "jellyfin", id); err != nil {
			t.Fatalf("its clean-up ended the film: %v", err)
		}
	}
	moved(a) // given up, not yet taken
	_, err = b.frontends.broker.StreamDecision(ctx, access, id)
	check(err)
	until(t, "former owner let go", func() bool { return !a.plays.Readable(ctx, record) })
	moved(a)
	check(quiet(b))
	if _, err := b.plays.Lookup(ctx, "jellyfin", id); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("quiet app on the server that has the play: %v", err)
	}
}

// A stop taken at a server that never loaded the play, such as the owner ending
// it from there, is announced by the server that plays it.
func TestStopOnAnotherServerIsAnnounced(t *testing.T) {
	pair := newServerPair(t)
	a, b := pair.apps[0], pair.apps[1]
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	until(t, "capable peer", func() bool { _, _ = a.cluster.Nodes(ctx); return a.plays.Enabled() })
	client, id, path := openDoorFilm(t, pair)
	client.call("GET", path, "")
	v, err := b.users.Owner(ctx)
	check(err)
	events, err := a.frontends.broker.Events(ctx, frontend.EventScope{Owner: true, Viewer: v})
	check(err)
	check(b.frontends.broker.Stop(frontend.ByViewer(ctx), frontend.SessionAccess{Protocol: "jellyfin", Owner: true, Viewer: v}, id))
	for event := range events {
		if event.Type == "SessionStopped" && event.SessionID == id {
			return
		}
	}
	t.Fatal("the server that plays the film never announced its end")
}

// With three servers another one than the drain's target can have taken a play
// the closing server gave up. Its requests follow it there.
func TestDrainFollowsAPlayToTheServerThatTookIt(t *testing.T) {
	pair := newServerPair(t)
	a, b := pair.apps[0], pair.apps[1]
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	until(t, "capable peer", func() bool { _, _ = a.cluster.Nodes(ctx); return a.plays.Enabled() })
	client, id, path := openDoorFilm(t, pair)
	client.call("GET", path, "")
	a.plays.BeginDrain()
	_, err := a.plays.Release(ctx)
	check(err)
	a.doorDrain.target = "the-drain-target"
	if got := a.drainDestination(ctx, "jellyfin", id); got != a.doorDrain.target {
		t.Fatalf("a play nobody has taken goes to %q", got)
	}
	v, err := b.users.Owner(ctx)
	check(err)
	_, err = b.frontends.broker.StreamDecision(ctx, frontend.SessionAccess{Protocol: "jellyfin", Device: frontend.Device{ID: "tv"}, Viewer: v}, id)
	check(err)
	if got := a.drainDestination(ctx, "jellyfin", id); got != b.cluster.Self().ID {
		t.Fatalf("a taken play goes to %q, want %q", got, b.cluster.Self().ID)
	}
}

func openDoorFilm(t *testing.T, pair *serverPair) (*balancedApp, string, string) {
	t.Helper()
	return openDoorItem(t, pair, pair.title.Key)
}

// openDoorItem has the Jellyfin app convert one item.
func openDoorItem(t *testing.T, pair *serverPair, key core.RatingKey) (*balancedApp, string, string) {
	t.Helper()
	ctx := t.Context()
	a := pair.apps[0]
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	check(err)
	token, err := grants.Issue(ctx, pair.owner, nil, "jellyfin", core.Device{ID: "tv"})
	check(err)
	client := &balancedApp{t: t, pair: pair, header: http.Header{"Authorization": {fmt.Sprintf(`MediaBrowser Client="TV", DeviceId="tv", Token=%q`, token)}}}
	guid := ids.RatingKeyGUID(key)
	body := `{"IsPlayback":true,"EnableDirectPlay":false,"EnableDirectStream":false,"EnableTranscoding":true,"DeviceProfile":{"MaxStreamingBitrate":150000,"TranscodingProfiles":[{"Container":"ts","Type":"Video","VideoCodec":"h264","AudioCodec":"aac","Protocol":"hls","Context":"Streaming"}]}}`
	var plan struct {
		PlaySessionID string
		MediaSources  []struct{ TranscodingURL string }
	}
	check(json.Unmarshal(client.call("POST", "/jellyfin/Items/"+guid+"/PlaybackInfo", body), &plan))
	id := plan.PlaySessionID
	client.next = 0
	return client, id, "/jellyfin" + plan.MediaSources[0].TranscodingURL
}

// Run only with a disposable database. The fixture driver pauses that
// container on each printed marker and unpauses it after the given interval.
func TestFilmDuringDatabasePause(t *testing.T) {
	if os.Getenv("ETHER_TEST_DOOR_PAUSE") == "" {
		t.Skip("requires external pause driver")
	}
	pair := newServerPair(t)
	ctx := t.Context()
	a, b := pair.apps[0], pair.apps[1]
	until(t, "capable peer", func() bool { _, _ = a.cluster.Nodes(ctx); return a.plays.Enabled() })
	// startMember serves Handler directly. Include the startup media gate and
	// the authenticated peer question as App.Run does.
	gate := func(app *App) string {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { app.dbOutage.Serve(app.Handler(), w, r) }))
		t.Cleanup(server.Close)
		return server.URL
	}
	pair.urls[0] = gate(a)
	pair.urls[1] = pair.urls[0]
	n := b.cluster.Self()
	n.Addrs = []string{gate(b)}
	a.placeServers.Store(&[]cluster.Node{n})
	a.liveTVWorker.Store(true)
	a.liveTVAlone.Store(false)
	go a.runPlaceQuestions(ctx)
	client, id, path := openDoorFilm(t, pair)
	var pieces []string
	for range 3 {
		base, err := url.Parse(path)
		if err != nil {
			t.Fatal(err)
		}
		list := string(client.call("GET", path, ""))
		for line := range strings.SplitSeq(list, "\n") {
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			u, err := base.Parse(strings.TrimSpace(line))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(list, "#EXT-X-STREAM-INF") {
				path = u.RequestURI()
				break
			}
			pieces = append(pieces, u.RequestURI())
		}
		if len(pieces) > 0 {
			break
		}
	}
	if len(pieces) < 8 {
		t.Fatalf("only %d pieces", len(pieces))
	}
	record, err := a.plays.Lookup(ctx, "jellyfin", id)
	if err != nil {
		t.Fatal(err)
	}
	read := func(i int) {
		t.Helper()
		start := time.Now()
		data := client.call("GET", pieces[i], "")
		if len(data) < 188 || data[0] != 0x47 || time.Since(start) > 2*time.Second {
			t.Fatalf("piece %d: %v bytes in %v, down=%v common=%v", i, len(data), time.Since(start), a.dbAvail.Down(), a.databaseAwayForAll())
		}
	}
	read(0)
	read(1)
	for _, seconds := range []int{5, 60} {
		fmt.Printf("PAUSE PROOF DATABASE %d\n", seconds)
		until(t, "database pause", func() bool {
			ping, done := context.WithTimeout(ctx, 200*time.Millisecond)
			defer done()
			return b.db.PingContext(ping) != nil
		})
		start := time.Now()
		for i := 0; time.Since(start) < time.Duration(seconds)*time.Second; i++ {
			read(2 + i%(len(pieces)-2))
			time.Sleep(time.Second)
		}
		until(t, "same lease regained", func() bool { return !a.dbAvail.Down() && a.plays.Current(ctx, record) })
		read(3)
		t.Logf("%ds pause survived by %s at epoch %d", seconds, id, record.Epoch)
	}
}
