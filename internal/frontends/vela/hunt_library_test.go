package vela

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
)

func TestHuntCancelledLibraryLiveStartReturnsSession(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	held, started, stopCalled := false, false, false
	sessions := frontendtest.Sessions{
		PlanFunc: func(context.Context, frontend.PlanRequest) (frontend.PlayPlan, error) {
			return frontend.PlayPlan{ID: "p", HLS: true}, nil
		},
		OpenFunc: func(context.Context, frontend.OpenRequest) (frontend.Session, error) {
			held = true
			return frontend.Session{ID: "s"}, nil
		},
		StartStreamFunc: func(context.Context, frontend.SessionAccess, string, frontend.StreamRequest) (string, error) {
			started = true
			cancel()
			return "", context.Canceled
		},
		StopFunc: func(cleanup context.Context, _ frontend.SessionAccess, id string) error {
			stopCalled = true
			if err := cleanup.Err(); err != nil {
				return err
			}
			if id == "s" {
				held = false
			}
			return nil
		},
	}
	views := []frontend.View{{ID: "42", LibraryID: 42, Type: frontend.TypeMovie, PluginID: "esports", KindKey: "matches", Tabs: []frontend.ViewTab{{ID: "live", Kind: "live"}}}}
	i := &instance{host: frontend.Host{
		Identity: identityFake{}, Experience: libraryLiveExperienceFake{views: views},
		Sessions: sessions, Capabilities: frontendtest.Capabilities{},
		LibraryLive: &libraryLiveSourceFake{streams: map[string]frontend.LibraryLiveStream{"match-1": {URL: "https://home.invalid/live.m3u8", Title: "match"}}},
	}}
	ctx = context.WithValue(ctx, bodyKey{}, json.RawMessage(`{"itemId":"match-1","tab":"live","client":{"device":{"id":"dev-1","name":"TV","platform":"web","appVersion":"0.2.0"},"protocolVersions":[0],"hls":true,"videoCodecs":["h264"],"audioCodecs":["aac"]}}`))
	r := httptest.NewRequestWithContext(ctx, "POST", "/vela/v0/libraries/42/live/play", nil)
	r.SetPathValue("id", "42")
	r.Header.Set("Authorization", "Bearer token")
	r.Header.Set("X-Vela-Device-Id", "dev-1")
	w := httptest.NewRecorder()
	i.libraryLivePlay(w, r)
	if !started || !stopCalled {
		t.Fatalf("failed start cleanup not reached: %d %s", w.Code, w.Body.String())
	}
	if held {
		t.Error("Stop inherited the cancelled request and could not release the library session")
	}
}
