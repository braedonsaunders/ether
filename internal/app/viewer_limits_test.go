package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontends/mediabrowser"
	"github.com/braedonsaunders/ether/internal/safety"
	"github.com/braedonsaunders/ether/internal/sessions"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/coder/websocket"
)

// Through the real broker and the Jellyfin frontend: the episodes-in-a-row
// limit refuses a new title with its text while the title of the sitting
// still plays; a limit warning arrives as a DisplayMessage and the stop as
// a Playstate Stop on the player's socket.
func TestWatchLimitsOnJellyfin(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	viewer := &core.Viewer{ID: 2}
	limits, err := safety.New(ctx, store.OpenTest(t))
	if err != nil {
		t.Fatal(err)
	}
	policy := safety.Policy{Timezone: "UTC", EpisodesInARow: 1}
	now := time.Now()
	if err := limits.RecordWatch(ctx, viewer.ID, policy, now.Add(-time.Minute), now, []core.RatingKey{core.MovieKey(5)}); err != nil {
		t.Fatal(err)
	}

	p := &activityPlayback{entries: map[string]*core.PlaySession{}}
	active := func(_ context.Context, id int64) (*core.Viewer, error) {
		if id != viewer.ID {
			return nil, core.ErrUnauthorized
		}
		return viewer, nil
	}
	events := sessions.NewEventBus(nil, active)
	defer events.Close()
	admit := func(ctx context.Context, v *core.Viewer, _ bool, _ time.Time) (*core.Viewer, error) {
		if err := limits.CheckWatchTime(ctx, v, policy, time.Now()); err != nil {
			return nil, err
		}
		return v, nil
	}
	current := func(_ context.Context, v *core.Viewer, _ bool, _ time.Time) (*core.Viewer, error) { return v, nil }
	broker, err := sessions.NewBroker(sessions.BrokerDeps{SurfacePolicy: sessionPolicy, Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, k core.RatingKey) (*core.Title, error) {
		return &core.Title{Key: k}, nil
	}, Playback: coldFixturePlayback{p}, Transcoder: activityTranscoder{}, Progress: activityProgress{}, ActiveViewer: active, CanPlay: func(*core.Viewer, bool, time.Time) bool { return true }, BitrateLimit: func(*core.Viewer) int { return 0 }, OnTimeline: func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {}, Events: events, FreshPlay: admit, CurrentPlay: current})
	if err != nil {
		t.Fatal(err)
	}
	defer broker.Close(ctx)
	ident := frontendtest.Identity{ResolveFunc: func(_ context.Context, token string) (*core.Viewer, error) {
		if token != "grant" {
			return nil, core.ErrUnauthorized
		}
		return viewer, nil
	}}
	inst, err := (mediabrowser.Jellyfin{MachineID: "test"}).Mount(ctx, frontend.Host{Identity: ident, Sessions: sessions.BindSurface(broker, "jellyfin"), Events: sessions.BindEvents(events, "jellyfin"), Capabilities: frontendtest.Capabilities{}})
	if err != nil {
		t.Fatal(err)
	}
	const auth = `MediaBrowser Client="TV", DeviceId="tv", Token="grant"`
	call := func(method, path, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", auth)
		inst.Handler().ServeHTTP(w, r)
		return w
	}

	// A new title is refused with the limit's text.
	w := call("POST", "/Items/"+ids.RatingKeyGUID(core.MovieKey(6))+"/PlaybackInfo", `{"EnableDirectPlay":true}`)
	if !strings.Contains(w.Body.String(), "enough episodes in a row") || len(p.Sessions()) != 0 {
		t.Fatalf("new title: %d %s", w.Code, w.Body)
	}
	// The sitting's own title still plays.
	w = call("POST", "/Items/"+ids.RatingKeyGUID(core.MovieKey(5))+"/PlaybackInfo", `{"EnableDirectPlay":true}`)
	if w.Code != http.StatusOK || len(p.Sessions()) != 1 {
		t.Fatalf("sitting title: %d %s", w.Code, w.Body)
	}
	playID := p.Sessions()[0].ID

	srv := httptest.NewServer(inst.Handler())
	defer srv.Close()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/socket?api_key=grant&deviceId=tv", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {auth}}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(websocket.StatusNormalClosure, "")
	next := func(messageType string) map[string]any {
		t.Helper()
		for {
			_, body, err := c.Read(ctx)
			if err != nil {
				t.Fatalf("waiting for %s: %v", messageType, err)
			}
			var msg struct {
				MessageType string
				Data        map[string]any
			}
			if json.Unmarshal(body, &msg) == nil && msg.MessageType == messageType {
				return msg.Data
			}
		}
	}
	// Let the socket subscribe before the server sends anything.
	if _, _, err := c.Read(ctx); err != nil {
		t.Fatal(err)
	}

	reached := broker.MessagePlayback(ctx, playID, 0, "5 min of watch time left today.")
	if len(reached) != 1 || reached[0].Protocol != "jellyfin" {
		t.Fatalf("message reached %+v", reached)
	}
	data := next("GeneralCommand")
	args, _ := data["Arguments"].(map[string]any)
	if data["Name"] != "DisplayMessage" || args["Text"] != "5 min of watch time left today." || args["Header"] != "Ether" || args["TimeoutMs"] != "10000" {
		t.Fatalf("display message = %v, want a brief toast", data)
	}
	// A stop's reason stays up until dismissed: no timeout.
	broker.MessagePlaybackSticky(ctx, playID, 0, "BEDTIME", true)
	data = next("GeneralCommand")
	args, _ = data["Arguments"].(map[string]any)
	if _, timed := args["TimeoutMs"]; args["Text"] != "BEDTIME" || timed {
		t.Fatalf("sticky message = %v", data)
	}
	if got := broker.MessagePlayback(ctx, playID, 0, strings.Repeat("x", sessions.MaxSessionMessage+1)); got != nil {
		t.Fatalf("an over-long message was sent: %+v", got)
	}
	// A stop looks the sessions up first and messages them after the stop,
	// once the player has left its playback screen.
	targets := broker.PlaybackSessions(playID)
	if len(targets) != 1 {
		t.Fatalf("playback sessions = %+v", targets)
	}
	if !broker.StopPlayback(ctx, playID) {
		t.Fatal("stop found no stream")
	}
	if data := next("Playstate"); data["Command"] != "Stop" {
		t.Fatalf("stop = %v", data)
	}
	broker.MessageSessions(ctx, targets, 0, "Screen time is over for today", true)
	data = next("GeneralCommand")
	args, _ = data["Arguments"].(map[string]any)
	if _, timed := args["TimeoutMs"]; args["Text"] != "Screen time is over for today" || timed {
		t.Fatalf("message after stop = %v", data)
	}
}

func TestViewerAlertBodyFitsAPlainToast(t *testing.T) {
	if got := alertBody("  Bedtime in\n5 min.  "); got != "Bedtime in 5 min." {
		t.Fatalf("short = %q", got)
	}
	long := alertBody(strings.Repeat("é", 400))
	if n := len([]rune(long)); n != viewerAlertBody || !strings.HasSuffix(long, "…") {
		t.Fatalf("long = %d runes %q", n, long)
	}
}
