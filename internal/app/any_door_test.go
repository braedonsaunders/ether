package app

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/identity"
)

type doorReady struct{ URL, Join, Token string }

// The fixture starts one full server in a child process so losing it runs
// neither broker cleanup nor graceful drain. The other lives in the test.
func TestJellyfinDoorLoss(t *testing.T) {
	t.Setenv(config.DatabaseURLEnv, "")
	t.Setenv(config.NodeRolesEnv, "")
	t.Setenv("ETHER_DEPLOYMENT_FILE", "")
	drain := os.Getenv("ETHER_TEST_DOOR_DRAIN") != ""
	protocol := os.Getenv("ETHER_TEST_DOOR_APP")
	if protocol == "" {
		protocol = "jellyfin"
	}
	dir := os.Getenv("ETHER_TEST_DOOR_DIR")
	child := dir != ""
	if !child {
		dir = t.TempDir()
	}
	movie := filepath.Join(dir, "movie.mp4")
	var slow func(time.Duration)
	ready := filepath.Join(dir, "ready")
	p := &serverPair{title: core.Title{Key: core.MovieKey(999), Type: core.TypeMovie, IDs: core.IDs{TMDB: 999}, Title: "Pair Fixture", Year: 2000, Released: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)}}
	p.ffmpeg, _ = exec.LookPath("ffmpeg")
	p.ffprobe, _ = exec.LookPath("ffprobe")
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	if !child {
		film := "testsrc2=size=640x360:rate=24"
		if os.Getenv("ETHER_TEST_DOOR_REMOTE") != "" {
			film = "testsrc2=size=1920x1080:rate=24"
		}
		p.database = clusterSchemaURL(t)
		if os.Getenv("ETHER_TEST_DOOR_SLOW") != "" {
			u, err := url.Parse(p.database)
			check(err)
			u.Host, slow = slowProxy(t, u.Host)
			p.database = u.String()
		}
		out, err := exec.CommandContext(ctx, p.ffmpeg, "-v", "error", "-f", "lavfi", "-i", film, "-f", "lavfi", "-i", "sine=frequency=440", "-t", "65", "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", "-movflags", "+faststart", movie).CombinedOutput()
		if err != nil {
			t.Fatalf("fixture: %v %s", err, out)
		}
	} else {
		p.database = os.Getenv("ETHER_TEST_DOOR_SCHEMA")
	}
	var err error
	p.media, err = os.ReadFile(movie)
	check(err)
	var usenet *doorUsenet
	if os.Getenv(doorUsenetEnv) != "" {
		if !child {
			usenet = startDoorUsenet(t, p.media)
		}
		p.sources = doorSources(t)
	}
	if child {
		// A door that codes differently from the one that takes over.
		p.ffmpeg = cmp.Or(os.Getenv("ETHER_TEST_DOOR_FFMPEG"), p.ffmpeg)
		p.startMember(t, filepath.Join(dir, "a"), 0, true)
		a := p.apps[0]
		tok, _, err := clusterconfig.NewToken(ctx, a.db, a.cfg, p.database, time.Hour)
		check(err)
		owner, err := a.users.Owner(ctx)
		check(err)
		grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
		check(err)
		token, err := grants.Issue(ctx, owner.ID, nil, protocol, core.Device{ID: "tv"})
		check(err)
		if protocol == "vela" {
			_, err = grants.IssueRefresh(ctx, "vela", token, core.Device{ID: "tv"})
			check(err)
		}
		raw, err := json.Marshal(doorReady{p.urls[0], tok.String(), token})
		check(err)
		check(os.WriteFile(ready+".new", raw, 0600))
		check(os.Rename(ready+".new", ready))
		until(t, "opening server sees peer", func() bool { _, _ = a.cluster.Nodes(ctx); return a.playStore().Enabled() })
		stop, done := signal.NotifyContext(ctx, syscall.SIGTERM)
		defer done()
		check(os.WriteFile(ready+".member", nil, 0600))
		if os.Getenv("ETHER_TEST_DOOR_REMOTE") != "" {
			// The other process adds the converting server now. A film is
			// converted there only once this server has reached its port.
			until(t, "converting server reached", func() bool { return a.reachesConverter(ctx, "") })
			check(os.WriteFile(ready+".converter", nil, 0600))
		}
		if drain {
			<-stop.Done()
			a.beginDoorDrain()
			if ok, _ := a.readyCheck(ctx); ok || a.doorDrain.target == "" {
				t.Fatal("missing drain target")
			}
			check(os.WriteFile(ready+".draining", nil, 0600))
			a.drainPrivate()
			return
		}
		<-ctx.Done()
		return
	}
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestJellyfinDoorLoss$", "-test.timeout=3m")
	cmd.Env = append(os.Environ(), "ETHER_TEST_DOOR_DIR="+dir, "ETHER_TEST_DOOR_SCHEMA="+p.database)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	check(cmd.Start())
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	var info doorReady
	until(t, "opening server", func() bool { raw, err := os.ReadFile(ready); return err == nil && json.Unmarshal(raw, &info) == nil })
	dirB := filepath.Join(dir, "b")
	_, err = clusterconfig.Join(ctx, clusterconfig.JoinOptions{DataDir: dirB, Token: info.Join})
	check(err)
	p.startMember(t, dirB, 1, true)
	b := p.apps[1]
	until(t, "second member", func() bool { nodes, err := b.cluster.Nodes(ctx); return err == nil && len(nodes) == 2 })
	until(t, "capable peer", func() bool { return b.playStore().Enabled() })
	until(t, "both servers see peer", func() bool { _, e := os.Stat(ready + ".member"); return e == nil })
	remote := os.Getenv("ETHER_TEST_DOOR_REMOTE") != ""
	if remote {
		p.apps[0] = b
		p.addConversionServer(t)
		p.apps[0] = nil
		until(t, "opening server reaches the converting one", func() bool { _, e := os.Stat(ready + ".converter"); return e == nil })
	}
	var door atomic.Pointer[url.URL]
	set := func(raw string) { u, err := url.Parse(raw); check(err); door.Store(u) }
	set(info.URL)
	proxy := httptest.NewServer(&httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(door.Load()) }})
	defer proxy.Close()
	survivor := p.urls[1]
	p.urls = [2]string{proxy.URL, proxy.URL}
	app := &balancedApp{t: t, pair: p, header: http.Header{"Authorization": {fmt.Sprintf(`MediaBrowser Client="TV", DeviceId="tv", Token=%q`, info.Token)}}}
	guid := ids.RatingKeyGUID(p.title.Key)
	// Run each mode in its own cluster with one active device.
	hls := os.Getenv("ETHER_TEST_DOOR_FILE") == ""
	var id, playlist, file string
	var stop func()
	switch protocol {
	case "plex":
		switch os.Getenv("ETHER_TEST_PLEX_MODE") {
		case "progressive":
			plexProgressiveRestart(app, b, func() { set(survivor) }, func() { set(info.URL) }, func() {
				check(cmd.Process.Kill())
				_ = cmd.Wait()
				time.Sleep(time.Second)
			})
			return
		case "restart":
			// The first server plays a copy, then the app starts the same
			// transcode ID again, converting, on the other one.
			set(survivor)
			plexDoorCopy(app)
			set(info.URL)
		case "split":
			set(survivor)
		}
		id, file, playlist, stop = plexDoorPlay(app, hls)
		set(info.URL)
	case "vela":
		app.header = http.Header{"Authorization": {"Bearer " + info.Token}, "X-Vela-Device-Id": {"tv"}}
		caps := `"maxWidth":1920,"maxHeight":1080,"containers":["mp4"]`
		if hls {
			caps = `"maxWidth":320,"maxHeight":180,"features":{"adaptiveHLS":true}`
		}
		var plan struct {
			SessionID string
			Paths     []struct{ URL, Transport string }
		}
		raw := app.call("POST", "/vela/v0/playback", fmt.Sprintf(`{"idempotencyKey":"start-tv","titleId":%q,"client":{"device":{"id":"tv"},%s,"videoCodecs":["h264"],"audioCodecs":["aac"],"hls":true}}`, guid, caps))
		check(json.Unmarshal(raw, &plan))
		if len(plan.Paths) == 0 || plan.Paths[0].Transport == "hls" != hls {
			t.Fatal("missing Vela plan")
		}
		id = plan.SessionID
		file, playlist = plan.Paths[0].URL, plan.Paths[0].URL
		stop = func() {
			app.call("GET", "/vela/v0/sessions/"+id, "")
			app.call("POST", "/vela/v0/sessions/"+id+"/commands", `{"idempotencyKey":"stop-tv","kind":"stop","sourceGeneration":1,"seekGeneration":1}`)
		}
	case "silo":
		app.header = http.Header{"Authorization": {"Bearer " + info.Token}, "X-Silo-Device-Id": {"tv"}, "X-Silo-Client": {"tv"}}
		var server struct {
			Installation string `json:"installation_id"`
		}
		var item struct {
			Versions []struct {
				FileID string `json:"file_id"`
			}
		}
		check(json.Unmarshal(app.call("GET", "/silo/api/v2/playback/capabilities", ""), &server))
		check(json.Unmarshal(app.call("GET", "/silo/api/v2/catalog/items/"+guid, ""), &item))
		owner, err := b.users.Owner(ctx)
		check(err)
		caps := `"codecs_video":["h264"],"codecs_audio":["aac"],"containers":["mp4"]`
		if hls {
			caps = `"codecs_video":["h264"],"codecs_audio":["aac"],"containers":["mpegts"],"max_resolution":"144p"`
		}
		var start struct {
			Plan      struct{ Stream struct{ URL, Kind string } } `json:"playback_plan"`
			SessionID string                                      `json:"session_id"`
		}
		raw := app.call("POST", "/silo/api/v2/playback/start", fmt.Sprintf(`{"protocol_version":3,"file_id":%q,"profile_id":"%d","installation_id":%q,"playback_attempt_id":"test-tv","client_capabilities":{%s}}`, item.Versions[0].FileID, owner.ID, server.Installation, caps))
		check(json.Unmarshal(raw, &start))
		id = start.SessionID
		file = "/silo" + start.Plan.Stream.URL
		playlist = file
		stop = func() {
			app.call("DELETE", "/silo/api/v2/playback/"+id, fmt.Sprintf(`{"installation_id":%q,"stop_id":"stop"}`, server.Installation))
		}
	default:
		var plan struct {
			PlaySessionID string
			MediaSources  []struct{ ID, TranscodingURL string }
		}
		body := fmt.Sprintf(`{"IsPlayback":true,"EnableDirectPlay":%t,"EnableDirectStream":%t,"EnableTranscoding":true,"DeviceProfile":{"MaxStreamingBitrate":350000,"TranscodingProfiles":[{"Container":"ts","Type":"Video","VideoCodec":"h264","AudioCodec":"aac","Protocol":"hls","Context":"Streaming"}]}}`, !hls, !hls)
		if remote {
			body = strings.Replace(body, "350000", "3000000", 1)
		}
		raw := app.call("POST", "/"+protocol+"/Items/"+guid+"/PlaybackInfo", body)
		check(json.Unmarshal(raw, &plan))
		if plan.PlaySessionID == "" || len(plan.MediaSources) == 0 {
			t.Fatal("missing plan")
		}
		id = plan.PlaySessionID
		file = "/" + protocol + "/Videos/" + guid + "/stream?static=true&mediaSourceId=" + plan.MediaSources[0].ID + "&PlaySessionId=" + id
		playlist = "/" + protocol + plan.MediaSources[0].TranscodingURL
		stop = func() {
			app.call("POST", "/"+protocol+"/Sessions/Playing/Stopped", fmt.Sprintf(`{"ItemId":%q,"PlaySessionId":%q,"PositionTicks":80000000}`, guid, id))
		}
	}
	var segments []string
	var initPiece []byte
	mode := os.Getenv("ETHER_TEST_PLEX_MODE")
	if mode == "dash" {
		initPiece, segments = plexDASH(app, playlist)
	} else if hls {
		initPiece, segments = doorHLS(app, playlist)
		if len(segments) < 6 {
			t.Fatalf("only %d segments", len(segments))
		}
	}
	read := func(n int) []byte {
		t.Helper()
		if hls {
			data := app.call("GET", segments[n], "")
			if len(data) < 188 || len(initPiece) == 0 && data[0] != 0x47 {
				t.Fatalf("invalid media segment %d, header %x, init bytes %d", n, data[:min(len(data), 16)], len(initPiece))
			}
			return data
		}
		offset := n * 65536
		got := app.call("GET", file, "", "Range", fmt.Sprintf("bytes=%d-%d", offset, offset+65535))
		if !bytes.Equal(got, p.media[offset:offset+65536]) {
			t.Fatalf("range %d mismatched", offset)
		}
		return got
	}
	read(0)
	read(1)
	before := read(2)
	t.Logf("HLS=%v session=%s opening pid=%d survivor=%d", hls, id, cmd.Process.Pid, os.Getpid())
	record, err := b.playStore().Lookup(ctx, protocol, id)
	check(err)
	if mode == "restart" {
		if record.Node == b.cluster.Self().ID || record.Epoch != 2 {
			t.Fatalf("the start on the other server did not replace the record: epoch %d", record.Epoch)
		}
		until(t, "first server lets go", func() bool { _, ok := b.frontends.broker.PlexSessionSource(id); return !ok })
	}
	var saved struct {
		Generation                int64
		Request                   core.HLSRequest
		PlayID, Revision, Release string
	}
	check(json.Unmarshal(record.Payload, &saved))
	if hls && (saved.Request.SessionID != id || saved.Request.Decision.VideoCopy) {
		t.Fatal("expected video conversion")
	}
	if remote && saved.Generation == 0 {
		t.Fatal("expected remote worker")
	}
	if saved.Revision == "" || saved.Release == "" {
		t.Fatal("missing release or revision")
	}
	if protocol == "jellyfin" && hls {
		set(survivor)
		at := time.Now()
		if !bytes.Equal(read(2), before) {
			t.Fatal("owner returned different media")
		}
		if elapsed := time.Since(at); elapsed >= 1400*time.Millisecond {
			t.Fatalf("healthy peer waited %v for a lease", elapsed)
		} else {
			t.Logf("healthy peer answered in %v", elapsed)
		}
		set(info.URL)
	}
	if mode == "report" {
		set(survivor)
		plexDoorReport(app, b, id, "alive")
		set(info.URL)
	}
	var trackKey int
	if protocol == "plex" && mode != "stop" {
		trackKey = plexActivityKey(app, id)
	}
	if usenet != nil {
		usenet.beforeLoss(t, b)
		defer usenet.afterLoss(t)
	}
	start := time.Now()
	if drain {
		check(cmd.Process.Signal(syscall.SIGTERM))
		until(t, "draining", func() bool { _, e := os.Stat(ready + ".draining"); return e == nil })
	} else {
		check(cmd.Process.Kill())
		_ = cmd.Wait()
		time.Sleep(time.Second)
		set(survivor)
	}
	if mode == "report" {
		// A paused app sends timelines and no media.
		until(t, "lease lapsed", func() bool { p, e := b.playStore().Lookup(ctx, protocol, id); return e == nil && !p.Pending })
		plexDoorReport(app, b, id, "dead")
	}
	if mode == "stop" {
		app.call("GET", "/status/sessions", "")
		app.call("GET", "/video/:/transcode/universal/stop?session="+id, "")
		if _, e := b.playStore().Lookup(ctx, protocol, id); !errors.Is(e, core.ErrNotFound) {
			t.Fatalf("stop: %v", e)
		}
		if _, ok := b.frontends.broker.PlexSessionSource(id); ok {
			t.Fatal("Stop restored the play")
		}
		return
	}
	headers := app.header
	if slow != nil {
		slowDoorLoss(app, slow, segments[3])
		return
	}
	if mode == "read" {
		u, e := url.Parse(segments[3])
		check(e)
		q := u.Query()
		q.Del("X-Ether-Stream-Token")
		u.RawQuery = q.Encode()
		segments[3] = u.RequestURI()
		app.header = http.Header{"X-Plex-Client-Identifier": {"wrong"}}
		denied := app.request(ctx, "GET", segments[3], "")
		denied.Body.Close()
		if denied.StatusCode < 400 {
			t.Fatal("read capability accepted for a different device")
		}
		if _, ok := b.frontends.broker.PlexSessionSource(id); ok {
			t.Fatal("unauthorized request restored the play")
		}
		app.header.Set("X-Plex-Client-Identifier", "tv")
	} else if mode == "hls" {
		app.header = nil
	}
	if drain && os.Getenv("ETHER_TEST_DOOR_STILL_ROUTED") == "" {
		set(survivor)
	}
	after := read(3)
	app.header = headers
	if drain {
		set(survivor)
	}
	t.Logf("first response after %v", time.Since(start))
	if hls {
		decode := exec.CommandContext(ctx, p.ffmpeg, "-v", "error", "-xerror", "-err_detect", "explode", "-i", "pipe:0", "-f", "null", "-")
		decode.Stdin = bytes.NewReader(bytes.Join([][]byte{initPiece, before, after}, nil))
		if out, err := decode.CombinedOutput(); err != nil {
			t.Fatalf("decode %v %s", err, out)
		}
	}
	if protocol == "plex" {
		resumed, err := b.playStore().Lookup(ctx, protocol, id)
		check(err)
		read(4)
		if mode == "hls" {
			read(5)
		}
		if k := plexActivityKey(app, id); k != trackKey {
			t.Fatalf("Plex session key changed from %d to %d", trackKey, k)
		}
		again, err := b.playStore().Lookup(ctx, protocol, id)
		check(err)
		if resumed.Node != b.cluster.Self().ID || resumed.Alias != record.Alias || again.Version != resumed.Version || again.Epoch != resumed.Epoch {
			t.Fatal("second read did not reuse restored opening")
		}
	} else {
		read(4)
	}
	peerGone(t, b)
	if os.Getenv(cardlessEnv) != "" {
		read(5)
	}
	var units int
	check(b.db.QueryRowContext(ctx, `SELECT count(*) FROM playback_live_sessions WHERE kind='session'`).Scan(&units))
	if units > 1 {
		t.Fatalf("double counted %d streams", units)
	}
	var owner string
	check(b.db.QueryRowContext(ctx, "SELECT node_id FROM plex_sessions WHERE id=? AND active=1", id).Scan(&owner))
	if owner != b.cluster.Self().ID {
		t.Fatal("registry did not move")
	}
	stop()
	until(t, "Stop tombstone", func() bool { _, e := b.playStore().Lookup(ctx, protocol, id); return errors.Is(e, core.ErrNotFound) })
	if _, err := b.playStore().Claim(ctx, record); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("stopped claim: %v", err)
	}
}

// doorHLS follows a master playlist to its media pieces.
func doorHLS(app *balancedApp, playlist string) (initPiece []byte, segments []string) {
	t := app.t
	t.Helper()
	for depth := 0; depth < 3 && len(segments) == 0; depth++ {
		base, err := url.Parse(playlist)
		if err != nil {
			t.Fatal(err)
		}
		list := string(app.call("GET", playlist, ""))
		for line := range strings.SplitSeq(list, "\n") {
			line = strings.TrimSpace(line)
			if rest, ok := strings.CutPrefix(line, `#EXT-X-MAP:URI="`); ok {
				ref, _, _ := strings.Cut(rest, `"`)
				u, err := base.Parse(ref)
				if err != nil {
					t.Fatal(err)
				}
				initPiece = app.call("GET", u.RequestURI(), "")
			}
			if line == "" || line[0] == '#' {
				continue
			}
			u, err := base.Parse(line)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(list, "#EXT-X-STREAM-INF") {
				playlist = u.RequestURI()
				break
			}
			segments = append(segments, u.RequestURI())
		}
	}
	return initPiece, segments
}

// reachesConverter reports whether this server can give a film to a server that
// only converts, to node where one is named: its own playback link stands, and
// that server's port has answered.
func (a *App) reachesConverter(ctx context.Context, node string) bool {
	nodes, err := a.cluster.Nodes(ctx)
	if err != nil || a.deployment.getPlayback() == nil {
		return false
	}
	for _, n := range nodes {
		if node != "" && n.ID != node {
			continue
		}
		var roles string
		if a.db.QueryRowContext(ctx, `SELECT roles FROM placement_targets WHERE node=?`, n.ID).Scan(&roles) == nil && strings.Contains(roles, "transcode") && !strings.Contains(roles, "server") &&
			a.deployment.workerPorts.Ready(n.ID, n.Incarnation, n.InternalAddress) {
			return true
		}
	}
	return false
}

// The database answers, but every step late, when the door is gone. The app is
// told to ask again, never that the film is gone, and it goes on once the
// database answers in time.
func TestFilmOnASlowDatabaseSurvivesItsDoor(t *testing.T) {
	t.Setenv("ETHER_TEST_DOOR_SLOW", "1")
	TestJellyfinDoorLoss(t)
}

func slowDoorLoss(app *balancedApp, slow func(time.Duration), piece string) {
	t := app.t
	t.Helper()
	ask := func() int {
		resp := app.request(t.Context(), http.MethodGet, piece, "")
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("piece: %d %.60q", resp.StatusCode, body)
		return resp.StatusCode
	}
	slow(600 * time.Millisecond)
	if status := ask(); status != http.StatusServiceUnavailable && status != http.StatusOK {
		t.Fatalf("a slow database ended the film: %d", status)
	}
	slow(0)
	for {
		switch status := ask(); status {
		case http.StatusOK:
			return
		case http.StatusServiceUnavailable:
			time.Sleep(time.Second)
		default:
			t.Fatalf("the film did not go on: %d", status)
		}
	}
}
