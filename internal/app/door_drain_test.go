package app

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// A closing server hands on what starts a play or names one it gave up. It
// answers everything else itself: it still holds it.
func TestDrainForwardsOnlyWhatTheOtherServerCanTake(t *testing.T) {
	released := map[string]bool{"given-up": true}
	for _, c := range []struct {
		protocol           frontend.Protocol
		method, path, body string
		play               string
		starts             bool
	}{
		{protocol: "jellyfin", method: "GET", path: "/jellyfin/sessions/media/given-up/grant/master.m3u8", play: "given-up"},
		{protocol: "jellyfin", method: "GET", path: "/jellyfin/Videos/1/stream?static=true&PlaySessionId=given-up", play: "given-up"},
		{protocol: "jellyfin", method: "POST", path: "/jellyfin/Sessions/Playing/Progress", body: `{"PlaySessionId":"given-up","PositionTicks":1}`, play: "given-up"},
		{protocol: "jellyfin", method: "POST", path: "/jellyfin/Items/1/PlaybackInfo", body: `{}`, starts: true},
		{protocol: "jellyfin", method: "POST", path: "/jellyfin/Sessions/Playing/Progress", body: `{"PlaySessionId":"kept-here"}`},
		{protocol: "jellyfin", method: "GET", path: "/jellyfin/Users/1/Views"},
		{protocol: "vela", method: "POST", path: "/vela/v0/playback", body: `{}`, starts: true},
		{protocol: "vela", method: "GET", path: "/vela/v0/home"},
		{protocol: "silo", method: "POST", path: "/silo/api/v2/playback/start", body: `{}`, starts: true},
		{protocol: "silo", method: "POST", path: "/silo/api/v2/playback/given-up/progress", body: `{}`, play: "given-up"},
		{protocol: "plex", method: "GET", path: "/video/:/transcode/universal/decision?session=new", starts: true},
		{protocol: "plex", method: "GET", path: "/video/:/transcode/universal/start.m3u8?session=new", starts: true},
		{protocol: "plex", method: "GET", path: "/video/:/transcode/universal/start.m3u8?session=kept-here&offset=60"},
		{protocol: "plex", method: "GET", path: "/video/:/transcode/universal/decision?transcodeSessionId=kept-here"},
		{protocol: "plex", method: "GET", path: "/:/timeline?session=given-up&state=playing", play: "given-up"},
		{protocol: "plex", method: "GET", path: "/video/:/transcode/universal/session/kept-here/base/0.ts"},
		{protocol: "plex", method: "GET", path: "/library/parts/1/file.mkv"},
	} {
		var body io.Reader
		if c.body != "" {
			body = strings.NewReader(c.body)
		}
		r := httptest.NewRequest(c.method, c.path, body)
		if got := namedPlay(r, released); got != c.play {
			t.Errorf("%s %s: play %q, want %q", c.method, c.path, got, c.play)
		}
		held := func(id string) bool { return id == "kept-here" }
		if got := startsPlay(c.protocol, r, held); got != c.starts {
			t.Errorf("%s %s: starts %t", c.method, c.path, got)
		}
		if c.method == http.MethodPost {
			if left, err := io.ReadAll(r.Body); err != nil || string(left) != c.body {
				t.Errorf("%s %s: body left %q %v", c.method, c.path, left, err)
			}
		}
	}
}

// What one play may have in flight is counted by its own ID. Openings have none
// and share only the limit of the whole server.
func TestCarriedRequestsAreCountedByPlay(t *testing.T) {
	var carried carriedSessions
	begin := func(play string) bool {
		_, ok := carried.begin(play)
		return ok
	}
	for range 4 * carriedPerSession {
		if !begin("") {
			t.Fatal("an opening was refused below the server's limit")
		}
	}
	for _, play := range []string{"one", "two"} {
		for range carriedPerSession {
			if !begin(play) {
				t.Fatalf("play %s was refused below its limit", play)
			}
		}
		if begin(play) {
			t.Fatalf("play %s went past its limit", play)
		}
	}
	for carried.all < carriedRequests {
		if !begin("") {
			t.Fatal("refused below the server's limit")
		}
	}
	if begin("") || begin("three") {
		t.Fatal("went past the server's limit")
	}
}

// A stopping server hands to a server it can reach, and keeps its plays when it
// can reach none.
func TestDrainTargetMustBeReachable(t *testing.T) {
	self := cluster.NewSolo(cluster.Local{Identity: cluster.Identity{NodeID: "self"}}, nil)
	a := &App{cluster: self, deployment: &deploymentRuntime{}}
	var nodes []cluster.Node
	for _, id := range []string{"one", "two"} {
		nodes = append(nodes, cluster.Node{ID: id, Live: true, Incarnation: "boot-" + id, InternalAddress: "https://" + id, ProtocolVersion: 1, Caps: cluster.Caps{PlayTakeover: true}})
	}
	for _, want := range []string{"one", "two", ""} {
		if got := a.drainTarget(nodes); got != want {
			t.Fatalf("hands to %q, want %q", got, want)
		}
		if want != "" {
			a.deployment.workerPorts.Failed(want, "boot-"+want, "https://"+want)
		}
	}
	// A restarted server is asked again.
	nodes[0].Incarnation = "boot-again"
	if got := a.drainTarget(nodes); got != "one" {
		t.Fatalf("hands to %q after a restart, want one", got)
	}
}
