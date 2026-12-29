package sessions

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// A player asks again after a 503 and ends the film at a 404. Only a refusal is a 404: rules
// or a title that could not be read, because the database is away, are not.
func TestMediaNobodyCouldCheckIsNoRefusal(t *testing.T) {
	ctx := t.Context()
	active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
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
		name         string
		rules, title error
		want         int
	}{
		{"allowed", nil, nil, http.StatusOK},
		{"rules not read", core.PlaybackPolicyUnavailable, nil, http.StatusServiceUnavailable},
		{"title not read", nil, away, http.StatusServiceUnavailable},
		{"no streaming away from home", core.PlaybackRemoteDisabled, nil, http.StatusNotFound},
		{"title taken away", nil, core.ErrNotFound, http.StatusNotFound},
		{"title not for this viewer", nil, core.ErrUnauthorized, http.StatusNotFound},
		{"allowed again", nil, nil, http.StatusOK},
	} {
		rules, title = tc.rules, tc.title
		w := httptest.NewRecorder()
		BindSurface(broker, "silo").(frontend.ScopedMedia).ServeMediaAccess(w, httptest.NewRequest(http.MethodGet, direct, nil), access)
		if w.Code != tc.want || (w.Code == http.StatusServiceUnavailable) != (w.Header().Get("Retry-After") != "") {
			t.Errorf("%s: %d %v, want %d", tc.name, w.Code, w.Header(), tc.want)
		}
	}
}
