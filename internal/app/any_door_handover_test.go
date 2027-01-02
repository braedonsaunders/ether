package app

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/clusterconfig"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/identity"
)

// otherEncoder is an ffmpeg that codes differently from this one's, as a card
// and a processor do: x264 with its fastest setting.
func otherEncoder(t *testing.T) string {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("requires ffmpeg")
	}
	other := filepath.Join(t.TempDir(), "ffmpeg")
	script := "#!/bin/sh\nfor a in \"$@\"; do shift; [ \"$a\" = veryfast ] && a=ultrafast; set -- \"$@\" \"$a\"; done\nexec " + ffmpeg + " \"$@\"\n"
	if err := os.WriteFile(other, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return other
}

// TestConvertingServerProcess is the process that only converts, for
// newConvertedFilm. It runs until it is killed.
func TestConvertingServerProcess(t *testing.T) {
	dir := os.Getenv("ETHER_TEST_CONVERTER")
	if dir == "" {
		t.Skip("started by a test that needs a converting server")
	}
	ctx := t.Context()
	if _, err := clusterconfig.Join(ctx, clusterconfig.JoinOptions{DataDir: dir, Token: os.Getenv("ETHER_TEST_CONVERTER_JOIN")}); err != nil {
		t.Fatal(err)
	}
	t.Setenv(config.NodeRolesEnv, string(config.RoleTranscode))
	cfg, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Update(func(c *config.Config) error {
		c.Server.InternalAddress = "https://127.0.0.1"
		c.Server.PrivatePort = 0
		c.Transcode.FFmpegPath, _ = exec.LookPath("ffmpeg")
		// A test that wants another kind of encoder here than at the doors.
		if other := os.Getenv("ETHER_TEST_CONVERTER_FFMPEG"); other != "" {
			c.Transcode.FFmpegPath = other
		}
		c.Transcode.FFprobePath, _ = exec.LookPath("ffprobe")
		c.Transcode.HWAccel = "none"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var logs io.Writer = io.Discard
	if os.Getenv("ETHER_TEST_LOG") != "" {
		logs = os.Stderr
		slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)).With("server", "converter"))
	}
	a, err := New(ctx, Options{DataDir: dir, Logger: slog.New(slog.NewTextHandler(logs, nil)).With("server", "converter")})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.startCluster(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := a.startPrivateRuntime(ctx); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "id"), []byte(a.cluster.Self().ID), 0o600); err != nil {
		t.Fatal(err)
	}
	<-ctx.Done()
}

// startConverter starts a server that only converts, and returns once the
// others can use it. kill ends it.
func startConverter(t *testing.T, a *App, pair *serverPair) (node string, kill func()) {
	t.Helper()
	ctx := t.Context()
	token, _, err := clusterconfig.NewToken(ctx, a.db, a.cfg, pair.joins, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	converter := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestConvertingServerProcess$", "-test.timeout=10m")
	converter.Env = append(os.Environ(), "ETHER_TEST_CONVERTER="+dir, "ETHER_TEST_CONVERTER_JOIN="+token.String())
	converter.Stdout, converter.Stderr = os.Stderr, os.Stderr
	if err := converter.Start(); err != nil {
		t.Fatal(err)
	}
	kill = sync.OnceFunc(func() { _ = converter.Process.Kill(); _ = converter.Wait() })
	t.Cleanup(kill)
	// A film may be run by either full server, so both have to reach it.
	until(t, "the conversion server is used", func() bool {
		raw, _ := os.ReadFile(filepath.Join(dir, "id"))
		node = string(raw)
		return node != "" && a.reachesConverter(ctx, node) && pair.apps[1].reachesConverter(ctx, node)
	})
	return node, kill
}

// convertedFilm is a film that a third server converts, asked for through the
// doors of two full servers.
type convertedFilm struct {
	t          *testing.T
	pair       *serverPair
	a          *App
	door, peer string // door is a's, the one the app asks first
	converter  string // its node ID
	kill       func() // ends the converting server
	session    string
	segments   []string
	next       int
	get        func(path string) (int, []byte)
	app        *balancedApp
	guid       string
	stop       func() // ends the play newConvertedFilm started
}

// newConvertedFilm starts the servers and plays the film's first two pieces.
func newConvertedFilm(t *testing.T, o pairOptions) *convertedFilm {
	t.Helper()
	ctx := t.Context()
	o.film, o.accept = cmp.Or(o.film, "testsrc2=size=1920x1080:rate=24"), true
	pair := newServerPairWith(t, o)
	a, b := pair.apps[0], pair.apps[1]
	f := &convertedFilm{t: t, pair: pair, a: a}
	f.converter, f.kill = startConverter(t, a, pair)

	// The doors serve as App.Run does, with the gate for an absent database.
	serve := func(app *App) *httptest.Server {
		s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { app.dbOutage.Serve(app.Handler(), w, r) }))
		holdPlayMedia(s.Config, nil)
		s.Start()
		t.Cleanup(s.Close)
		return s
	}
	door, peer := serve(a), serve(b)
	f.door, f.peer, pair.urls[0] = door.URL, peer.URL, door.URL
	// The servers ask each other about an absent database, as under App.Run.
	n := b.cluster.Self()
	n.Addrs = []string{peer.URL}
	a.placeServers.Store(&[]cluster.Node{n})
	a.liveTVWorker.Store(true)
	a.liveTVAlone.Store(false)
	go a.runPlaceQuestions(ctx)

	guid := ids.RatingKeyGUID(pair.title.Key)
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	access, err := grants.Issue(ctx, pair.owner, nil, "jellyfin", core.Device{ID: "tv"})
	if err != nil {
		t.Fatal(err)
	}
	f.app = &balancedApp{t: t, pair: pair, header: http.Header{"Authorization": {fmt.Sprintf(`MediaBrowser Client="TV", DeviceId="tv", Token=%q`, access)}}}
	f.guid = guid
	f.get = func(path string) (int, []byte) {
		t.Helper()
		f.app.next = 0
		resp := f.app.request(ctx, http.MethodGet, path, "")
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, body
	}
	// Until the converting server has told what it can do, a play is converted
	// at the door; that one is stopped and asked for again.
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(time.Second) {
		f.stop = f.open("ts", 0)
		f.play()
		f.play()
		var node string
		if a.db.QueryRowContext(ctx, `SELECT session,node FROM placement_sessions WHERE retired=0`).Scan(&f.session, &node) == nil && node == f.converter {
			return f
		}
		if time.Now().After(deadline) {
			t.Fatalf("nothing is converted on the other server: %q", node)
		}
		f.stop()
	}
}

// open asks for a new play as a Jellyfin app does: the playlist spans the whole
// film, and the app picks the pieces. It returns how to stop it.
func (f *convertedFilm) open(container string, resume time.Duration) (stop func()) {
	t := f.t
	t.Helper()
	var plan struct {
		PlaySessionID string
		MediaSources  []struct{ TranscodingURL string }
	}
	f.app.next = 0
	raw := f.app.call(http.MethodPost, "/jellyfin/Items/"+f.guid+"/PlaybackInfo", fmt.Sprintf(`{"IsPlayback":true,"StartTimeTicks":%d,"EnableDirectPlay":false,"EnableDirectStream":false,"EnableTranscoding":true,"DeviceProfile":{"MaxStreamingBitrate":3000000,"TranscodingProfiles":[{"Container":%q,"Type":"Video","VideoCodec":"h264","AudioCodec":"aac","Protocol":"hls","Context":"Streaming"}]}}`, resume.Nanoseconds()/100, container))
	if err := json.Unmarshal(raw, &plan); err != nil || len(plan.MediaSources) == 0 {
		t.Fatalf("no plan: %s", raw)
	}
	f.segments, f.next = nil, 0
	for playlist := "/jellyfin" + plan.MediaSources[0].TranscodingURL; len(f.segments) == 0; {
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
	if len(f.segments) < 10 {
		t.Fatalf("%d segments", len(f.segments))
	}
	return func() {
		f.app.next = 0
		f.app.call(http.MethodDelete, "/jellyfin/Videos/ActiveEncodings?DeviceId=tv&PlaySessionId="+plan.PlaySessionID, "")
	}
}

// at plays the piece the app skips to.
func (f *convertedFilm) at(piece int) {
	f.t.Helper()
	f.next = piece
	f.play()
}

// play asks for the next piece once. It is never told of an error: a web player
// ends on one. A server that can't give the piece yet holds the request.
func (f *convertedFilm) play() {
	f.t.Helper()
	if f.next == len(f.segments) {
		f.t.Fatal("the film is over")
	}
	if status, body := f.get(f.segments[f.next]); status != http.StatusOK || len(body) == 0 {
		f.t.Fatalf("segment %d: %d %.100s", f.next, status, body)
	}
	f.next++
}

// The server that holds a converted film can lose it to another one, after a
// database outage that outlasted its lease, while it is still the one asked.
func TestFilmGoesOnWhenAnotherServerTakesItOver(t *testing.T) {
	ctx := t.Context()
	f := newConvertedFilm(t, pairOptions{})
	db := f.a.db
	var holder, other, boot string
	if err := db.QueryRowContext(ctx, `SELECT node FROM clusterplayback_coordinators WHERE session=?`, f.session).Scan(&holder); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `SELECT id,incarnation FROM cluster_nodes WHERE id<>? AND id<>?`, holder, f.converter).Scan(&other, &boot); err != nil {
		t.Fatal(err)
	}
	given := time.Now().Add(time.Minute).UnixMilli()
	if _, err := db.ExecContext(ctx, `UPDATE clusterplayback_coordinators SET node=?,boot=?,epoch=epoch+1,deadline=? WHERE session=?`, other, boot, given, f.session); err != nil {
		t.Fatal(err)
	}
	until(t, "the other server takes the film up", func() bool {
		var deadline int64
		return db.QueryRowContext(ctx, `SELECT deadline FROM clusterplayback_coordinators WHERE session=?`, f.session).Scan(&deadline) == nil && deadline != given
	})
	for _, asked := range []string{f.door, f.peer, f.door, f.peer} {
		f.pair.urls[0] = asked
		f.play()
	}
}
