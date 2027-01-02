package vela

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

type skipMarkersFake struct {
	key    frontend.RatingKey
	ranges []frontend.MarkerRange
}

func (f skipMarkersFake) CachedMarkers(_ context.Context, key frontend.RatingKey, _ frontend.MediaInfo) ([]frontend.MarkerRange, error) {
	if key != f.key {
		return nil, nil
	}
	return f.ranges, nil
}

// A Vela plan carries the cached intro/credits ranges Plex serves as Marker
// elements, in seconds, with final only on the tail credits range.
func TestVelaPlaybackPlanCarriesSkipMarkers(t *testing.T) {
	key := frontend.EpisodeKey(10, 1, 2)
	sess := &versionsSessionsFake{}
	sess.planFunc = func(context.Context, frontend.PlanRequest) (frontend.PlayPlan, error) {
		plan := retryPlayPlan()
		plan.Media.Duration = 50 * time.Minute
		plan.Media.Streams = []frontend.StreamInfo{{Type: "video", Codec: "h264"}}
		return plan, nil
	}
	ranges := []frontend.MarkerRange{
		{Type: "credits", StartMS: 2_940_000, EndMS: 3_000_000, Final: true},
		{Type: "recap", StartMS: 0, EndMS: 30_000},
		{Type: "preview", StartMS: 2_990_000, EndMS: 3_000_000},
		{Type: "intro", StartMS: 30_500, EndMS: 92_250},
		{Type: "credits", StartMS: 2_880_000, EndMS: 2_910_000, Final: true},
	}
	exp := frontendtest.Experience{
		ItemFunc: func(context.Context, frontend.ItemRequest) (frontend.ItemDetail, error) {
			return frontend.ItemDetail{Title: frontend.Title{Key: key, Type: frontend.TypeEpisode, Title: "Half Loop"}}, nil
		},
		UserDataFunc: func(context.Context, *frontend.Viewer, []frontend.RatingKey) (map[frontend.RatingKey]frontend.WatchStatus, error) {
			return map[frontend.RatingKey]frontend.WatchStatus{}, nil
		},
	}
	host := frontend.Host{Identity: identityFake{}, Experience: exp, Sessions: sess, Capabilities: frontendtest.Capabilities{}, SkipMarkers: skipMarkersFake{key: key, ranges: ranges}}
	inst, err := (Frontend{DB: openVelaTestReplayDB(t), ReplayKey: make([]byte, 32)}).Mount(context.Background(), host)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close(context.Background()) })

	intro := map[string]any{"kind": "intro", "startSeconds": 30.5, "endSeconds": 92.25}
	credits := map[string]any{"kind": "credits", "startSeconds": 2880.0, "endSeconds": 2910.0}
	final := map[string]any{"kind": "credits", "startSeconds": 2940.0, "endSeconds": 3000.0, "final": true}
	for _, tc := range []struct {
		name, features string
		want           []map[string]any
	}{
		// Older apps labelled unknown kinds as credits.
		{"older app", ``, []map[string]any{intro, credits, final}},
		{"recap and preview", `,"features":{"recapPreviewMarkers":true}`, []map[string]any{
			{"kind": "recap", "startSeconds": 0.0, "endSeconds": 30.0},
			intro, credits, final,
			{"kind": "preview", "startSeconds": 2990.0, "endSeconds": 3000.0},
		}},
	} {
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, velaReq("POST", "/vela/v0/playback", `{"idempotencyKey":"play-markers-`+tc.name+`","titleId":"`+ids.RatingKeyGUID(key)+`","positionSeconds":0,"client":{"device":{"id":"dev-1"}`+tc.features+`}}`))
		if w.Code != 200 {
			t.Fatalf("%s: playback = %d %s", tc.name, w.Code, w.Body.String())
		}
		var plan struct {
			Markers []map[string]any `json:"markers"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &plan); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(plan.Markers, tc.want) {
			t.Fatalf("%s: markers = %v, want %v", tc.name, plan.Markers, tc.want)
		}
	}
}

type mutableSkipMarkersFake struct {
	mu     sync.Mutex
	key    frontend.RatingKey
	ranges []frontend.MarkerRange
}

func (f *mutableSkipMarkersFake) CachedMarkers(_ context.Context, key frontend.RatingKey, _ frontend.MediaInfo) ([]frontend.MarkerRange, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if key != f.key {
		return nil, nil
	}
	return append([]frontend.MarkerRange(nil), f.ranges...), nil
}

func (f *mutableSkipMarkersFake) set(ranges ...frontend.MarkerRange) {
	f.mu.Lock()
	f.ranges = ranges
	f.mu.Unlock()
}

func TestSessionMarkersWarmedPublishesPlanWithMarkersWithoutReload(t *testing.T) {
	testSessionMarkersWarmed(t, false)
}

func TestSessionMarkersWarmedBetweenPlanAndSubscriptionPublishesPlan(t *testing.T) {
	testSessionMarkersWarmed(t, true)
}

func testSessionMarkersWarmed(t *testing.T, beforeSubscribe bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	key := frontend.EpisodeKey(10, 1, 2)
	fake := &mutableSkipMarkersFake{key: key}
	intro := frontend.MarkerRange{Type: "intro", StartMS: 30_500, EndMS: 92_250}
	events := make(chan frontend.Event)
	sessions := frontendtest.Sessions{
		PlanFunc: func(context.Context, frontend.PlanRequest) (frontend.PlayPlan, error) {
			return frontend.PlayPlan{ID: "plan", ETag: "source", Decision: core.Decision{Kind: core.DecisionDirectPlay}, Media: core.MediaInfo{Container: "mkv", Size: 1024, Duration: 25 * time.Minute, Streams: []core.StreamInfo{{Type: "video", Index: 0, Codec: "h264"}}}}, nil
		},
		OpenFunc: func(context.Context, frontend.OpenRequest) (frontend.Session, error) {
			return frontend.Session{ID: "session"}, nil
		},
		StartStreamFunc: func(context.Context, frontend.SessionAccess, string, frontend.StreamRequest) (string, error) {
			return "/sessions/media/session/grant/file", nil
		},
		EventsFunc: func(context.Context, frontend.EventScope) (<-chan frontend.Event, error) {
			if beforeSubscribe {
				// Warm after the first plan read, before the watcher can receive events.
				fake.set(intro)
			}
			return events, nil
		},
	}
	inst := &instance{ctx: ctx, host: frontend.Host{Identity: identityFake{}, Sessions: sessions, Capabilities: frontendtest.Capabilities{}, SkipMarkers: fake}, sessions: map[string]*playSession{}}
	raw, _ := json.Marshal(object{"titleId": ids.RatingKeyGUID(key), "positionSeconds": 0.0, "client": object{"device": object{"id": "device"}}})
	r := httptest.NewRequest("POST", "/vela/v0/test", nil)
	r.SetPathValue("id", "session")
	r.Header.Set("Authorization", "Bearer access")
	r.Header.Set("X-Vela-Device-Id", "device")
	r = r.WithContext(context.WithValue(r.Context(), bodyKey{}, json.RawMessage(raw)))
	w := httptest.NewRecorder()
	inst.playback(w, r)
	if w.Code != 200 {
		t.Fatalf("playback %d %s", w.Code, w.Body.String())
	}
	// Check the response, not the live plan: the watcher can already be running.
	var first object
	if err := json.Unmarshal(w.Body.Bytes(), &first); err != nil {
		t.Fatal(err)
	}
	if first["markers"] != nil || first["sourceGeneration"] != float64(1) || first["seekGeneration"] != float64(1) {
		t.Fatalf("start markers/source/seek = %v/%v/%v", first["markers"], first["sourceGeneration"], first["seekGeneration"])
	}
	ps := inst.sessions["session"]
	if !beforeSubscribe {
		// Synchronize with the event loop so its initial cache read cannot
		// accidentally satisfy the notification test.
		select {
		case events <- frontend.Event{}:
		case <-ctx.Done():
			t.Fatal("watcher did not start")
		}
		fake.set(intro)
		select {
		case events <- frontend.Event{Type: "SessionMarkersWarmed", ViewerID: 1, Item: key, SessionID: "play-session"}:
		case <-ctx.Done():
			t.Fatal("watcher did not receive warm event")
		}
	}
	for {
		ps.mu.Lock()
		signal := ps.signal
		for _, event := range ps.events {
			plan, _ := event["plan"].(object)
			markers, _ := plan["markers"].([]any)
			if event["type"] != "plan" || len(markers) == 0 {
				continue
			}
			source, seek := ps.source, ps.seek
			ps.mu.Unlock()
			want := []any{object{"kind": "intro", "startSeconds": 30.5, "endSeconds": 92.25}}
			if !reflect.DeepEqual(markers, want) {
				t.Fatalf("published markers = %v, want %v", markers, want)
			}
			if source != 1 || seek != 1 || plan["sourceGeneration"] != first["sourceGeneration"] || plan["seekGeneration"] != first["seekGeneration"] {
				t.Fatalf("generations changed: source=%v seek=%v", plan["sourceGeneration"], plan["seekGeneration"])
			}
			return
		}
		ps.mu.Unlock()
		select {
		case <-signal:
		case <-ctx.Done():
			t.Fatal("no plan event with markers after warm")
		}
	}
}
