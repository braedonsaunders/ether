package sessions

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// A player asks again after a 503 and ends the film at a 404. Only a refusal is a 404: a
// viewer, rules or a title that could not be read, because the database is away, are not.
func TestMediaNobodyCouldCheckIsNoRefusal(t *testing.T) {
	ctx := t.Context()
	var account error
	active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, account }
	events := NewEventBus(nil, active)
	defer events.Close()
	var rules, title error
	lookup := func(_ context.Context, _ *core.Viewer, _ core.Device, k core.RatingKey) (*core.Title, error) {
		return &core.Title{Key: k}, title
	}
	broker, err := NewBroker(BrokerDeps{SurfacePolicy: testSessionPolicy, Events: events,
		Playback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 4}, Transcoder: &fakeMediaTranscoder{sessions: map[string]*fakeMediaSession{}},
		Live: &policyLive{}, Progress: &fakeProgress{}, ActiveViewer: active,
		FreshPlay:    func(_ context.Context, v *core.Viewer, _ bool, _ time.Time) (*core.Viewer, error) { return v, rules },
		CanPlay:      func(*core.Viewer, bool, time.Time) bool { return true },
		BitrateLimit: func(*core.Viewer) int { return 0 }, OnTimeline: func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
		Lookup: lookup, MediaLookup: lookup})
	if err != nil {
		t.Fatal(err)
	}
	defer broker.Close(ctx)
	access := frontend.SessionAccess{Viewer: &core.Viewer{ID: 2}, Device: core.Device{ID: "device"}, Protocol: "silo"}
	plan, err := broker.Plan(ctx, frontend.PlanRequest{Viewer: access.Viewer, Device: access.Device, Protocol: "silo", Item: core.MovieKey(42), Intent: frontend.PlayIntent{Options: core.DecideOptions{DirectPlay: true, DirectStream: true}}})
	if err != nil {
		t.Fatal(err)
	}
	session, err := broker.Open(ctx, frontend.OpenRequest{Viewer: access.Viewer, Device: access.Device, Protocol: "silo", PlanID: plan.ID})
	if err != nil {
		t.Fatal(err)
	}
	direct, err := broker.StartStream(ctx, access, session.ID, frontend.StreamRequest{Format: frontend.StreamDirect})
	if err != nil {
		t.Fatal(err)
	}
	away := fmt.Errorf("read the title: %w", sql.ErrConnDone)
	for _, tc := range []struct {
		name                  string
		rules, title, account error
		want                  int
	}{
		{"allowed", nil, nil, nil, http.StatusOK},
		{"rules not read", core.PlaybackPolicyUnavailable, nil, nil, http.StatusServiceUnavailable},
		{"title not read", nil, away, nil, http.StatusServiceUnavailable},
		{"viewer not read", nil, nil, away, http.StatusServiceUnavailable},
		{"no streaming away from home", core.PlaybackRemoteDisabled, nil, nil, http.StatusNotFound},
		{"title taken away", nil, core.ErrNotFound, nil, http.StatusNotFound},
		{"title not for this viewer", nil, core.ErrUnauthorized, nil, http.StatusNotFound},
		{"viewer deleted", nil, nil, sql.ErrNoRows, http.StatusNotFound},
		{"viewer switched off", nil, nil, core.ErrUnauthorized, http.StatusNotFound},
		{"allowed again", nil, nil, nil, http.StatusOK},
	} {
		rules, title, account = tc.rules, tc.title, tc.account
		w := httptest.NewRecorder()
		BindSurface(broker, "silo").(frontend.ScopedMedia).ServeMediaAccess(w, httptest.NewRequest(http.MethodGet, direct, nil), access)
		if w.Code != tc.want || (w.Code == http.StatusServiceUnavailable) != (w.Header().Get("Retry-After") != "") {
			t.Errorf("%s: %d %v, want %d", tc.name, w.Code, w.Header(), tc.want)
		}
	}
	// What the app says about its play is not refused either, while nobody can
	// look: a 401 signs some apps out.
	for name, away := range map[string]func(){
		"viewer not read": func() { rules, title, account = nil, nil, sql.ErrConnDone },
		"rules not read":  func() { rules, title, account = core.PlaybackPolicyUnavailable, nil, nil },
		"title not read":  func() { rules, title, account = nil, sql.ErrConnDone, nil },
	} {
		away()
		_, subtitle := broker.SubtitleURL(ctx, access, session.ID, 2, "vtt")
		for what, err := range map[string]error{
			"report":   broker.Report(ctx, access, session.ID, frontend.Timeline{State: "playing", Position: time.Second}),
			"subtitle": subtitle,
		} {
			if err == nil || errors.Is(err, core.ErrUnauthorized) {
				t.Errorf("%s, %s: %v", what, name, err)
			} else if _, _, seconds := frontend.PlaybackPending(err); seconds == 0 {
				t.Errorf("%s, %s: the app is not told to ask again: %v", what, name, err)
			}
		}
	}
}
