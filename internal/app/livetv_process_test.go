package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterconfig"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/livetv"
)

// Lose the full server that holds both the broker and the only provider
// line. The client never issues a second open, even through a new door.
func TestLiveProcessTakeover(t *testing.T) { runLiveProcess(t, "kill") }
func TestLiveProcessLostHost(t *testing.T) { runLiveProcess(t, "silent") }

// A second line free at the provider does not hurry the takeover: nothing opens a
// second connection while the lost server's place still stands.
func TestLiveProcessFreeLine(t *testing.T)   { runLiveProcess(t, "free") }
func TestLiveProcessAbsentPeer(t *testing.T) { runLiveProcess(t, "absent") }
func TestLiveProcessExpired(t *testing.T)    { runLiveProcess(t, "expired") }
func TestLiveProcessRestart(t *testing.T)    { runLiveProcess(t, "restart") }

// The server is told to stop, as a container is: the channel goes on.
func TestLiveProcessStop(t *testing.T) { runLiveProcess(t, "stop") }

func runLiveProcess(t *testing.T, mode string) {
	t.Setenv(config.DatabaseURLEnv, "")
	t.Setenv(config.NodeRolesEnv, "")
	t.Setenv("ETHER_DEPLOYMENT_FILE", "")
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dir := os.Getenv("ETHER_TEST_LIVE_DIR")
	child := dir != ""
	if !child {
		dir = t.TempDir()
	}
	p := &serverPair{title: core.Title{Key: core.MovieKey(999), Type: core.TypeMovie, IDs: core.IDs{TMDB: 999}, Title: "Pair Fixture", Year: 2000, Released: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)}}
	p.ffmpeg, _ = exec.LookPath("ffmpeg")
	p.ffprobe, _ = exec.LookPath("ffprobe")
	type opened struct{ Master, ID, Item string }
	publish := func(name string, value any) {
		raw, err := json.Marshal(value)
		check(err)
		name = filepath.Join(dir, name)
		check(os.WriteFile(name+".new", raw, 0600))
		check(os.Rename(name+".new", name))
	}
	var exited chan error
	wait := func(name string, done func() bool) {
		t.Helper()
		for ; !done(); time.Sleep(50 * time.Millisecond) {
			select {
			case err := <-exited:
				exited = nil
				t.Fatalf("opening server exited during %s: %v", name, err)
			default:
			}
		}
	}
	read := func(name string, dest any) {
		wait(name, func() bool {
			raw, err := os.ReadFile(filepath.Join(dir, name))
			return err == nil && json.Unmarshal(raw, dest) == nil
		})
	}
	if child {
		p.database = os.Getenv("ETHER_TEST_LIVE_DB")
		p.startMember(t, filepath.Join(dir, "a"), 0, true)
		a := p.apps[0]
		// As in the server, the signal that stops it ends Live TV placement
		// while it is still draining.
		serving := ctx
		if os.Getenv("ETHER_TEST_LIVE_MODE") == "stop" {
			signalled, done := signal.NotifyContext(ctx, syscall.SIGTERM)
			defer done()
			serving = signalled
		}
		defer a.startLiveTVPlacement(serving)()
		tok, _, err := clusterconfig.NewToken(ctx, a.db, a.cfg, p.database, time.Hour)
		check(err)
		owner, err := a.users.Owner(ctx)
		check(err)
		grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
		check(err)
		dev := core.Device{ID: "tv"}
		token, err := grants.Issue(ctx, owner.ID, nil, "jellyfin", dev)
		check(err)
		publish("join", doorReady{p.urls[0], tok.String(), token})
		wait("capable peer", func() bool { return a.liveTVWorkAllowed() && a.playStore().Enabled() })
		// The panel says how many lines the account has.
		_, err = a.livetv.ImportSource(ctx, livetv.Source{ID: "limited", Name: "Limited", Auth: &livetv.SourceAuth{Type: "xtream", Server: os.Getenv("ETHER_TEST_LIVE_SOURCE"), Username: "u", Password: "p"}, LoginPool: true, TuneGapSeconds: -1})
		check(err)
		list, err := a.livetv.Channels(ctx)
		check(err)
		// This server is the one that reads the channel, and the one lost.
		nodes, err := a.cluster.Nodes(ctx)
		check(err)
		other := ""
		for _, n := range nodes {
			if n.ID != a.cluster.Self().ID {
				other = n.ID
			}
		}
		channel := ""
		for _, c := range list {
			if livetv.ViewerRoute(c.ID, a.cluster.Self().ID) < livetv.ViewerRoute(c.ID, other) {
				channel = c.ID
			}
		}
		if channel == "" {
			t.Fatal("no channel of this server among", len(list))
		}
		req := frontend.PlanRequest{Protocol: "jellyfin", Channel: channel, Viewer: owner, Device: dev, Caps: core.ClientCaps{ClientID: frontend.PlaybackClientID("jellyfin", dev.ID)}}
		broker := a.frontends.broker
		plan, err := broker.Plan(ctx, req)
		check(err)
		pub, err := broker.Open(ctx, frontend.OpenRequest{Protocol: req.Protocol, Viewer: owner, PlanID: plan.ID, Device: dev})
		check(err)
		path, err := broker.StartStream(ctx, frontend.SessionAccess{Viewer: owner, Device: dev, Protocol: req.Protocol}, pub.ID, frontend.StreamRequest{Format: frontend.StreamHLS})
		check(err)
		grant, resource, _ := strings.Cut(strings.TrimPrefix(path, "/sessions/media/"+pub.ID+"/"), "/")
		item, err := ids.StringGUID(ids.Channel, channel)
		check(err)
		master := "/jellyfin/Videos/" + item + "/master.m3u8?" + url.Values{"MediaGrant": {grant}, "PlaySessionId": {pub.ID}, "MediaResource": {resource}}.Encode()
		publish("opened", opened{master, pub.ID, item})
		if os.Getenv("ETHER_TEST_LIVE_MODE") == "stop" {
			publish("waiting", true)
			<-serving.Done()
			a.beginDoorDrain()
			a.drainPrivate()
			return
		}
		<-ctx.Done()
		return
	}
	p.database = clusterSchemaURL(t)
	media, err := exec.CommandContext(ctx, p.ffmpeg, "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=320x240:rate=24", "-f", "lavfi", "-i", "sine=frequency=440", "-t", "4", "-c:v", "libx264", "-preset", "ultrafast", "-g", "24", "-c:a", "aac", "-f", "mpegts", "pipe:1").Output()
	check(err)
	lines := 1
	if mode == "free" {
		lines = 2
	}
	opening := time.Now()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/player_api.php" && r.URL.Query().Get("action") == "get_live_streams":
			// Enough that each of two servers is the home of some.
			list := make([]string, 16)
			for i := range list {
				list[i] = fmt.Sprintf(`{"stream_id":%d,"name":"X%d","stream_type":"live"}`, i+1, i+1)
			}
			fmt.Fprintf(w, "[%s]", strings.Join(list, ","))
			return
		case r.URL.Path == "/player_api.php" && r.URL.Query().Get("action") != "":
			fmt.Fprint(w, `[]`)
			return
		case r.URL.Path == "/player_api.php":
			fmt.Fprintf(w, `{"user_info":{"auth":1,"status":"Active","max_connections":"%d","allowed_output_formats":["m3u8"]},"server_info":{}}`, lines)
			return
		case r.URL.Path == "/xmltv.php":
			fmt.Fprint(w, `<?xml version="1.0"?><tv></tv>`)
			return
		}
		if strings.HasSuffix(r.URL.Path, ".ts") {
			w.Header().Set("Content-Type", "video/mp2t")
			w.Write(media)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		if mode == "stop" {
			// A provider whose channel goes on: one more piece every four seconds.
			n := int(time.Since(opening) / (4 * time.Second))
			fmt.Fprintf(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:%d\n#EXTINF:4,\n/s%d.ts\n#EXTINF:4,\n/s%d.ts\n#EXTINF:4,\n/s%d.ts\n", n, n, n+1, n+2)
			return
		}
		fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:17\n#EXTINF:4,\n/a.ts\n#EXTINF:4,\n/b.ts\n")
	}))
	defer up.Close()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLiveProcessTakeover$", "-test.timeout=3m")
	cmd.Env = append(os.Environ(), "ETHER_TEST_LIVE_DIR="+dir, "ETHER_TEST_LIVE_DB="+p.database, "ETHER_TEST_LIVE_SOURCE="+up.URL, "ETHER_TEST_LIVE_MODE="+mode)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	check(cmd.Start())
	exited = make(chan error, 1)
	go func(done chan error) { done <- cmd.Wait() }(exited)
	defer func() {
		if exited != nil {
			_ = cmd.Process.Kill()
			<-exited
		}
	}()
	var info doorReady
	read("join", &info)
	dirB := filepath.Join(dir, "b")
	_, err = clusterconfig.Join(ctx, clusterconfig.JoinOptions{DataDir: dirB, Token: info.Join})
	check(err)
	var play opened
	var b *App
	startPeer := func(t *testing.T) {
		p.startMember(t, dirB, 1, true)
		b = p.apps[1]
		t.Cleanup(b.startLiveTVPlacement(t.Context()))
		wait("live placement", func() bool { return b.liveTVWorkAllowed() && b.playStore().Enabled() })
		read("opened", &play)
		b.livetv.LineupWritten(ctx)
	}
	if mode == "restart" {
		// The peer that was present at tune time has itself shut down.
		if !t.Run("join", startPeer) {
			return
		}
	} else {
		startPeer(t)
	}
	var door atomic.Pointer[url.URL]
	set := func(raw string) { u, err := url.Parse(raw); check(err); door.Store(u) }
	set(info.URL)
	proxy := httptest.NewServer(&httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(door.Load()) }})
	defer proxy.Close()
	survivor := p.urls[1]
	client := &balancedApp{t: t, pair: &serverPair{urls: [2]string{proxy.URL, proxy.URL}}, header: http.Header{"Authorization": {fmt.Sprintf(`MediaBrowser Client="TV", DeviceId="tv", Token=%q`, info.Token)}}}
	playlist := func() (int, int, string) {
		t.Helper()
		raw := string(client.call("GET", play.Master, ""))
		_, line, ok := strings.Cut(raw, "#EXT-X-MEDIA-SEQUENCE:")
		var n int
		if !ok || !strings.Contains(raw, "#EXTINF:") {
			t.Fatalf("invalid media list %.120s", raw)
		}
		_, err := fmt.Sscanf(line, "%d", &n)
		check(err)
		return n, strings.Count(raw, "#EXTINF:"), raw
	}
	piece := func(body string) {
		t.Helper()
		master, err := url.Parse(play.Master)
		check(err)
		for line := range strings.SplitSeq(body, "\n") {
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			u, err := master.Parse(line)
			check(err)
			if got := client.call("GET", u.RequestURI(), ""); !bytes.Equal(got, media) {
				t.Fatalf("bad segment %d bytes", len(got))
			}
			return
		}
		t.Fatal("no segment")
	}
	before, count, list := playlist()
	piece(list)
	// Another server hands the app's request to the one that plays, and what
	// that one answers reaches the app as it is.
	if mode != "restart" { // where the other server has stopped by now
		set(survivor)
		_, _, handed := playlist()
		piece(handed)
		set(info.URL)
	}
	var snap *routedPlay
	if mode != "restart" {
		wait("first checkpoint", func() bool {
			rec, err := b.playStore().Lookup(ctx, "live", play.ID)
			check(err)
			snap, err = decodeLive(rec)
			check(err)
			return snap.worker == rec.Node && snap.holder != "" && snap.last != nil
		})
		var remaining int64
		for ; ; time.Sleep(25 * time.Millisecond) {
			check(b.db.QueryRowContext(ctx, "SELECT until_ms - CAST(EXTRACT(EPOCH FROM clock_timestamp())*1000 AS BIGINT) FROM livetv_login_slots WHERE holder=?", snap.holder).Scan(&remaining))
			if remaining <= 6000 {
				break
			}
		}
		t.Logf("provider lease at kill %dms", remaining)
	} else {
		// Wait for the asynchronous checkpoint before taking the process down.
		time.Sleep(500 * time.Millisecond)
	}
	start := time.Now()
	if mode == "stop" {
		wait("waiting for the stop", func() bool { _, err := os.Stat(filepath.Join(dir, "waiting")); return err == nil })
		start = time.Now()
		check(cmd.Process.Signal(syscall.SIGTERM))
		set(survivor)
		// The list has to keep moving, and every newest piece has to be there.
		last, moved, fresh := before, time.Now(), 0
		for fresh < 8 {
			res := client.request(ctx, "GET", play.Master, "")
			raw, err := io.ReadAll(res.Body)
			res.Body.Close()
			check(err)
			_, line, ok := strings.Cut(string(raw), "#EXT-X-MEDIA-SEQUENCE:")
			if res.StatusCode != 200 || !ok {
				t.Fatalf("after %v: %d %.200s", time.Since(start), res.StatusCode, raw)
			}
			var n int
			_, err = fmt.Sscanf(line, "%d", &n)
			check(err)
			n += strings.Count(string(raw), "#EXTINF:")
			if n > last {
				t.Logf("after %v: list ends at %d, stood %v", time.Since(start), n, time.Since(moved))
				last, moved = n, time.Now()
				fresh++
				lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
				master, err := url.Parse(play.Master)
				check(err)
				u, err := master.Parse(lines[len(lines)-1])
				check(err)
				seg := client.request(ctx, "GET", u.RequestURI(), "")
				got, err := io.ReadAll(seg.Body)
				seg.Body.Close()
				if err != nil || seg.StatusCode != 200 || !bytes.Equal(got, media) {
					t.Fatalf("after %v: newest piece %d: %d, %d bytes, %v", time.Since(start), n, seg.StatusCode, len(got), err)
				}
			} else if time.Since(moved) > 2*time.Second && int(time.Since(moved)/time.Second) != int((time.Since(moved)-200*time.Millisecond)/time.Second) {
				t.Logf("after %v: list still ends at %d, lines held %d", time.Since(start), n, len(b.livetv.ViewingSessions()))
			}
			time.Sleep(200 * time.Millisecond)
		}
		return
	}
	check(cmd.Process.Kill())
	<-exited
	exited = nil
	if mode == "silent" {
		// The old address still routes, but the machine no longer replies.
		blackhole, err := net.Listen("tcp", "127.0.0.1:0")
		check(err)
		defer blackhole.Close()
		_, err = b.db.ExecContext(ctx, "UPDATE cluster_nodes SET internal_address=? WHERE id=?", "https://"+blackhole.Addr().String(), snap.worker)
		check(err)
		b.members.Store(nil)
	} else if mode == "absent" {
		// Losing the pod address cannot serve as proof the holder has gone.
		_, err := b.db.ExecContext(ctx, "DELETE FROM cluster_nodes WHERE id=?", snap.worker)
		check(err)
		b.members.Store(nil)
	} else if mode == "restart" {
		p.startMember(t, filepath.Join(dir, "a"), 0, true)
		b = p.apps[0]
		defer b.startLiveTVPlacement(ctx)()
		wait("restarted alone", func() bool { return b.liveTVWorkAllowed() && !b.playStore().Enabled() })
		survivor = p.urls[0]
		t.Logf("restart ready after %v", time.Since(start))
		start = time.Now()
	}
	set(survivor)
	if mode == "expired" {
		_, err := b.db.ExecContext(ctx, "UPDATE clusterplayback_plays SET expires=0 WHERE kind='live' AND alias=?", play.ID)
		check(err)
		res := client.request(ctx, "GET", play.Master, "")
		defer res.Body.Close()
		if res.StatusCode != 404 || len(b.livetv.ViewingSessions()) != 0 {
			t.Fatalf("expired playlist: %d", res.StatusCode)
		}
		return
	}
	for {
		after, _, next := playlist()
		var lines int
		var ttl int64
		check(b.db.QueryRowContext(ctx, "SELECT count(*),coalesce(max(until_ms - CAST(EXTRACT(EPOCH FROM clock_timestamp())*1000 AS BIGINT)),0) FROM livetv_login_slots").Scan(&lines, &ttl))
		if lines > 1 {
			t.Fatalf("overlapping login claims: %d", lines)
		}
		t.Logf("after %v: sequence %d lines %d ttl %dms workers %d", time.Since(start), after, lines, ttl, len(b.livetv.ViewingSessions()))
		if after >= before+count {
			if strings.Count(next, "#EXT-X-DISCONTINUITY\n") != 1 {
				t.Fatalf("missing discontinuity %.200s", next)
			}
			piece(next)
			t.Logf("same Jellyfin URL, first fresh piece %v, sequence %d -> %d", time.Since(start), before, after)
			break
		}
		if after != before {
			t.Fatalf("playlist did not advance %d -> %d", before, after)
		}
		time.Sleep(150 * time.Millisecond)
	}
	if os.Getenv(cardlessEnv) != "" {
		peerGone(t, b)
		_, _, next := playlist()
		piece(next)
	}
	if mode == "absent" {
		active := b.livetv.ViewingSessions()
		if len(active) != 1 {
			t.Fatal("expected a single viewer")
		}
		check(b.stopOwnerSession(active[0].ID))
	} else {
		client.call("POST", "/jellyfin/Sessions/Playing/Stopped", fmt.Sprintf(`{"ItemId":%q,"PlaySessionId":%q}`, play.Item, play.ID))
	}
	res := client.request(ctx, "GET", play.Master, "")
	defer res.Body.Close()
	if res.StatusCode != 404 {
		t.Fatalf("stopped playlist: %d", res.StatusCode)
	}
}
