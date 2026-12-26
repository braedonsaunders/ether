package app

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterconfig"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/identity"
)

type conversionServer struct {
	app  *App
	stop func()
	left chan struct{} // closed when the cluster has seen it go
}

// addConversionServer lets a server that only converts join the cluster.
func (p *serverPair) addConversionServer(t *testing.T) *conversionServer {
	t.Helper()
	ctx := t.Context()
	dir := t.TempDir()
	token, _, err := clusterconfig.NewToken(ctx, p.apps[0].db, p.apps[0].cfg, p.database, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := clusterconfig.Join(ctx, clusterconfig.JoinOptions{DataDir: dir, Token: token.String()}); err != nil {
		t.Fatal(err)
	}
	t.Setenv(config.NodeRolesEnv, string(config.RoleTranscode))
	defer t.Setenv(config.NodeRolesEnv, "")
	cfg, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	if err := cfg.Update(func(c *config.Config) error {
		c.Server.InternalAddress = "https://127.0.0.1"
		c.Server.PrivatePort = 0
		c.Transcode.FFmpegPath, c.Transcode.FFprobePath = p.ffmpeg, p.ffprobe
		c.Transcode.HWAccel = "none"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	a, err := New(ctx, Options{DataDir: dir, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.startCluster(ctx); err != nil {
		t.Fatal(err)
	}
	stopPrivate, err := a.startPrivateRuntime(ctx)
	if err != nil {
		t.Fatal(err)
	}
	server := &conversionServer{app: a, left: make(chan struct{})}
	server.stop = sync.OnceFunc(func() {
		stopPrivate()
		a.stopCluster()
		close(server.left)
		a.Close()
	})
	t.Cleanup(server.stop)
	id := a.cluster.Self().ID
	// It takes no film before its ffmpeg has told what it can do.
	unknown := func() bool {
		why := a.deployment.encoder.DistributedRefusal(core.HLSRequest{Info: core.MediaInfo{Container: "mkv"}, Decision: core.Decision{Kind: core.DecisionTranscode}})
		return strings.HasPrefix(why, "ffmpeg did not tell")
	}
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(50 * time.Millisecond) {
		var roles string
		if err := p.apps[0].db.QueryRowContext(ctx, `SELECT roles FROM placement_targets WHERE node=?`, id).Scan(&roles); err == nil && strings.Contains(roles, "transcode") && !unknown() && p.apps[0].deployment.getPlayback() != nil {
			return server
		}
		if time.Now().After(deadline) {
			t.Fatal("the conversion server is never used")
		}
	}
}

// The only server that converts goes away in the middle of a film. The film goes
// on where it was, on the full server itself.
func TestFilmGoesOnWhenTheServerThatConvertsItIsLost(t *testing.T) {
	// Long and large enough that the conversion is not over at once.
	pair := newServerPairWith(t, pairOptions{film: "testsrc2=size=1920x1080:rate=24", seconds: 240})
	ctx := t.Context()
	converting := pair.addConversionServer(t)
	a := pair.apps[0]
	guid := ids.RatingKeyGUID(pair.title.Key)
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	token, err := grants.Issue(ctx, pair.owner, nil, "jellyfin", core.Device{ID: "tv"})
	if err != nil {
		t.Fatal(err)
	}
	app := &balancedApp{t: t, pair: pair, header: http.Header{"Authorization": {fmt.Sprintf(`MediaBrowser Client="TV", DeviceId="tv", Token=%q`, token)}}}
	call := func(method, path, body string) []byte {
		t.Helper()
		app.next = 0
		return app.call(method, path, body)
	}
	var plan struct {
		PlaySessionID string
		MediaSources  []struct{ TranscodingURL string }
	}
	raw := call(http.MethodPost, "/jellyfin/Items/"+guid+"/PlaybackInfo", `{"IsPlayback":true,"EnableDirectPlay":false,"EnableDirectStream":false,"EnableTranscoding":true,"DeviceProfile":{"MaxStreamingBitrate":3000000,"TranscodingProfiles":[{"Container":"ts","Type":"Video","VideoCodec":"h264","AudioCodec":"aac","Protocol":"hls","Context":"Streaming"}]}}`)
	if err := json.Unmarshal(raw, &plan); err != nil || len(plan.MediaSources) == 0 {
		t.Fatalf("no plan: %s", raw)
	}
	var segments []string
	for playlist := "/jellyfin" + plan.MediaSources[0].TranscodingURL; len(segments) == 0; {
		base, err := url.Parse(playlist)
		if err != nil {
			t.Fatal(err)
		}
		list := string(call(http.MethodGet, playlist, ""))
		for line := range strings.SplitSeq(list, "\n") {
			line = strings.TrimSpace(line)
			if line == "" || line[0] == '#' {
				continue
			}
			child, err := base.Parse(line)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(list, "#EXT-X-STREAM-INF") {
				playlist = child.RequestURI()
				break
			}
			segments = append(segments, child.RequestURI())
		}
	}
	if len(segments) < 8 {
		t.Fatalf("%d segments", len(segments))
	}
	// An app asks for the next segment once a second here, and again when it
	// is told to.
	next := 0
	play := func() {
		t.Helper()
		if next == len(segments) {
			t.Fatal("the film is over")
		}
		for deadline := time.Now().Add(time.Minute); ; {
			app.next = 0
			resp := app.request(ctx, http.MethodGet, segments[next], "")
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err == nil && resp.StatusCode == http.StatusOK && len(body) > 0 {
				break
			}
			if resp.StatusCode != http.StatusServiceUnavailable || time.Now().After(deadline) {
				t.Fatalf("segment %d: %d %v %.100s", next, resp.StatusCode, err, body)
			}
		}
		next++
	}
	play()
	play()
	var node string
	if err := a.db.QueryRowContext(ctx, `SELECT node FROM placement_sessions WHERE retired=0`).Scan(&node); err != nil || node != converting.app.cluster.Self().ID {
		t.Fatalf("nothing is converted on the other server: %q, %v", node, err)
	}
	if len(a.transcoder.Sessions()) != 0 {
		t.Fatal("the full server converts the film itself from the start")
	}
	go converting.stop()
	for away := false; !away; {
		play()
		select {
		case <-converting.left:
			away = true
		case <-time.After(time.Second):
		}
	}
	for range 5 {
		play()
	}
	call(http.MethodPost, "/jellyfin/Sessions/Playing/Stopped", fmt.Sprintf(`{"ItemId":%q,"PlaySessionId":%q,"PositionTicks":50000000}`, guid, plan.PlaySessionID))
}

// A cluster with a deployment file, as the Kubernetes chart makes one, has the
// same way out as one that has set itself up.
func TestFullServerWithDeploymentFileTakesOverConversions(t *testing.T) {
	pair := newServerPairWith(t, pairOptions{accept: true})
	a := pair.apps[0]
	placed := *a.deployment.getPlacement()
	options, err := a.buildClusterPlaybackOptionsWithGuard(&deploymentRuntime{settings: a.deployment.settings}, &placed, a.deployment.getGuard())
	if err != nil {
		t.Fatal(err)
	}
	if options.LocalRecovery == nil {
		t.Error("a film ends when its conversion server is lost")
	}
	if options.FullServerOffload || options.Encoder != nil {
		t.Error("the full server converts for others although nobody asked for it")
	}
}
