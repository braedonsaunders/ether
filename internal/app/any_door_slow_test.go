package app

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/store"
)

// lateDatabase is a door to the test PostgreSQL that can hold every query back.
type lateDatabase struct{ delay atomic.Int64 }

func newLateDatabase(t *testing.T) *lateDatabase {
	t.Helper()
	base, err := url.Parse(os.Getenv(store.TestPostgresEnv))
	if err != nil || base.Host == "" {
		t.Skip("set " + store.TestPostgresEnv + " to run cluster boot tests")
	}
	target := base.Host
	if base.Port() == "" {
		target = net.JoinHostPort(target, "5432")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	slow := &lateDatabase{}
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			server, err := net.Dial("tcp", target)
			if err != nil {
				client.Close()
				continue
			}
			go func() { _, _ = io.Copy(client, server); client.Close() }()
			go func() {
				defer server.Close()
				buf := make([]byte, 32<<10)
				for {
					n, err := client.Read(buf)
					if n > 0 {
						time.Sleep(time.Duration(slow.delay.Load()))
						if _, e := server.Write(buf[:n]); e != nil {
							return
						}
					}
					if err != nil {
						return
					}
				}
			}()
		}
	}()
	base.Host = listener.Addr().String()
	t.Setenv(store.TestPostgresEnv, base.String())
	return slow
}

// A database that is only slow cuts nothing. With its play row locked, a
// film's pieces, reports and player commands go on, and the newest position is
// written when the database answers. One so slow that the health check fails is
// an outage: the film still plays, and its app hears of the outage as for a dead
// database.
func TestFilmPlaysOnASlowDatabase(t *testing.T) {
	for _, protocol := range []string{"jellyfin", "vela"} {
		t.Run(protocol, func(t *testing.T) { testFilmOnASlowDatabase(t, protocol) })
	}
}

func testFilmOnASlowDatabase(t *testing.T, protocol string) {
	slow := newLateDatabase(t)
	pair := newServerPair(t)
	ctx := t.Context()
	a, b := pair.apps[0], pair.apps[1]
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	eventually := func(cond func() bool) {
		for !cond() {
			time.Sleep(50 * time.Millisecond)
		}
	}
	eventually(func() bool { _, _ = a.cluster.Nodes(ctx); return a.plays.Enabled() })
	// Include the media gate and the question to the other server, as App.Run does.
	gate := func(app *App) string {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { app.dbOutage.Serve(app.Handler(), w, r) }))
		t.Cleanup(server.Close)
		return server.URL
	}
	door := gate(a)
	pair.urls = [2]string{door, door}
	n := b.cluster.Self()
	n.Addrs = []string{gate(b)}
	a.placeServers.Store(&[]cluster.Node{n})
	a.liveTVWorker.Store(true)
	a.liveTVAlone.Store(false)
	go a.runPlaceQuestions(ctx)

	var client *balancedApp
	var id, playlist string
	// report sends the player's position; command is what its buttons send.
	var report func(seconds int)
	command := func() {}
	switch protocol {
	case "jellyfin":
		client, id, playlist = openDoorFilm(t, pair)
		guid := ids.RatingKeyGUID(pair.title.Key)
		report = func(seconds int) {
			client.call("POST", "/jellyfin/Sessions/Playing/Progress", fmt.Sprintf(`{"ItemId":%q,"PlaySessionId":%q,"PositionTicks":%d,"IsPaused":false}`, guid, id, int64(seconds)*1e7))
		}
	case "vela":
		grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
		check(err)
		token, err := grants.Issue(ctx, pair.owner, nil, "vela", core.Device{ID: "tv"})
		check(err)
		_, err = grants.IssueRefresh(ctx, "vela", token, core.Device{ID: "tv"})
		check(err)
		client = &balancedApp{t: t, pair: pair, header: http.Header{"Authorization": {"Bearer " + token}, "X-Vela-Device-Id": {"tv"}}}
		var plan struct {
			SessionID, SelectedPathID string
			Paths                     []struct{ URL string }
		}
		check(json.Unmarshal(client.call("POST", "/vela/v0/playback", fmt.Sprintf(`{"idempotencyKey":"start-tv","titleId":%q,"client":{"device":{"id":"tv"},"maxWidth":320,"maxHeight":180,"features":{"adaptiveHLS":true},"videoCodecs":["h264"],"audioCodecs":["aac"],"hls":true}}`, ids.RatingKeyGUID(pair.title.Key))), &plan))
		if len(plan.Paths) == 0 {
			t.Fatal("missing Vela plan")
		}
		id, playlist = plan.SessionID, plan.Paths[0].URL
		sequence := 0
		report = func(seconds int) {
			sequence++
			client.call("POST", "/vela/v0/sessions/"+id+"/observations", fmt.Sprintf(`{"sourceGeneration":1,"seekGeneration":1,"sequence":%d,"positionSeconds":%d,"state":"playing","selectedPathId":%q}`, sequence, seconds, plan.SelectedPathID))
		}
		presses := 0
		command = func() {
			for _, kind := range []string{"pause", "resume"} {
				presses++
				client.call("POST", "/vela/v0/sessions/"+id+"/commands", fmt.Sprintf(`{"idempotencyKey":"press-%d","kind":%q,"sourceGeneration":1,"seekGeneration":1}`, presses, kind))
			}
		}
	}

	var pieces []string
	for depth := 0; depth < 3 && len(pieces) == 0; depth++ {
		base, err := url.Parse(playlist)
		check(err)
		list := string(client.call("GET", playlist, ""))
		for line := range strings.SplitSeq(list, "\n") {
			line = strings.TrimSpace(line)
			if line == "" || line[0] == '#' {
				continue
			}
			u, err := base.Parse(line)
			check(err)
			if strings.Contains(list, "#EXT-X-STREAM-INF") {
				playlist = u.RequestURI()
				break
			}
			pieces = append(pieces, u.RequestURI())
		}
	}
	if len(pieces) < 4 {
		t.Fatalf("only %d pieces", len(pieces))
	}
	next := 0
	read := func() {
		t.Helper()
		if data := client.call("GET", pieces[next%4], ""); len(data) < 188 {
			t.Fatalf("piece %d: %d bytes: %v", next%4, len(data), client.failed)
		}
		next++
	}
	position := func() int {
		status, err := a.state.Get(ctx, pair.owner, pair.title.Key)
		if err != nil {
			return -1
		}
		return int(status.ViewOffset / time.Second)
	}
	read()
	read()
	report(10)
	record, err := a.plays.Lookup(ctx, protocol, id)
	check(err)

	// Another transaction holds the play's row for 10 s, so that neither the
	// lease nor the position can be written.
	tx, err := b.db.BeginTx(ctx, nil)
	check(err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, "SELECT 1 FROM clusterplayback_plays WHERE session=? FOR UPDATE", id)
	check(err)
	for locked := time.Now(); time.Since(locked) < 10*time.Second; time.Sleep(500 * time.Millisecond) {
		read()
		report(20)
		command()
	}
	check(tx.Rollback())
	eventually(func() bool { return position() == 20 })

	// Every query answers 3 s late, too late for the health check.
	slow.delay.Store(int64(3 * time.Second))
	eventually(a.dbAvail.Down)
	for range 6 {
		read()
		time.Sleep(500 * time.Millisecond)
	}
	slow.delay.Store(0)
	eventually(func() bool { return !a.dbAvail.Down() })
	eventually(func() bool { return a.plays.Current(ctx, record) })
	read()
	report(32)
	eventually(func() bool { return position() == 32 })
	read()
	if latest, ok := a.plays.Newest(protocol, id); ok {
		// What the owner holds is what a server that takes over will find.
		eventually(func() bool {
			latest, _ = a.plays.Newest(protocol, id)
			row, err := a.plays.Lookup(ctx, protocol, id)
			return err == nil && row.Version == latest.Version && row.Epoch == record.Epoch
		})
	} else {
		t.Fatal("the owner lost its play")
	}
}
