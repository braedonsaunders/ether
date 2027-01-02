package mediabrowser

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/livetv"
)

// What a provider answered is a number for the owner. A viewer reads a plain sentence, as in
// every other app. That all connections are in use stays what it is.
func TestAViewerReadsNoNumberOfTheProvider(t *testing.T) {
	for _, tc := range []struct {
		err              error
		language, wanted string
	}{
		{&livetv.TuneError{Code: "provider_http", Stage: "upstream_headers", UpstreamStatus: 403}, "", "This channel is unavailable right now."},
		{&livetv.TuneError{Code: "provider_http", Stage: "upstream_headers", UpstreamStatus: 503}, "de", "Dieser Sender ist zurzeit nicht verfügbar."},
		{livetv.ErrProviderBusy, "", "All connections of this TV source are in use. Try again when one is free."},
	} {
		w, r := httptest.NewRecorder(), httptest.NewRequest("POST", "/Items/1/PlaybackInfo", nil)
		r.Header.Set("Accept-Language", tc.language)
		(&instance{}).liveTuneError(w, r, tc.err)
		var got struct{ Message, ErrorCode, LiveTVErrorCode string }
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.Message != tc.wanted || got.ErrorCode == "" || got.LiveTVErrorCode == "" {
			t.Errorf("%v: %v %+v, want %q", tc.err, err, got, tc.wanted)
		}
	}
}

// anySessions keeps the embedded field clear of the interface's Sessions method.
type anySessions = frontend.Sessions

type toldSessions struct {
	anySessions
	told []string
}

func (s *toldSessions) TellDevice(_ context.Context, a frontend.SessionAccess, text string) {
	s.told = append(s.told, a.Device.ID+": "+text)
}

// Jellyfin Web words a refused play from its ErrorCode and drops the Message. A reason
// only Ether knows also goes to the player that asked.
func TestARefusalsReasonReachesThePlayer(t *testing.T) {
	recording := &core.RecordingHoldsError{Holds: core.RecordingLine, Cause: livetv.ErrProviderBusy}
	bedtime := &core.ErrBedtime{NextAllowedAt: time.Date(2030, 1, 1, 7, 0, 0, 0, time.UTC)}
	for _, tc := range []struct {
		err  error
		told bool
	}{
		{recording, true},
		{&core.ViewerStreamLimitError{Viewer: "v", InUse: 1, Limit: 1}, true},
		{bedtime, true},
		{&core.RecordingNodeOfflineError{Node: "attic"}, true},
		{livetv.ErrProviderBusy, true}, // a stream limit too: "rate limits"
		{errors.New("broken"), false},
	} {
		for _, film := range []bool{false, true} {
			sessions := &toldSessions{}
			i := &instance{protocol: "jellyfin", host: frontend.Host{Sessions: sessions}}
			w, r := httptest.NewRecorder(), httptest.NewRequest("POST", "/Items/1/PlaybackInfo", nil)
			r.Header.Set("Authorization", `MediaBrowser Client="Web", DeviceId="tv", Token="t"`)
			r = r.WithContext(context.WithValue(r.Context(), principalKey{}, principal{viewer: &frontend.Viewer{ID: 1}}))
			if film {
				i.playbackInfoFailure(w, r, &frontend.Viewer{ID: 1}, "plan", tc.err)
			} else {
				i.liveTuneError(w, r, tc.err)
			}
			var got struct{ Message string }
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			want := []string(nil)
			if tc.told && got.Message != "" {
				want = []string{"tv: " + got.Message}
			}
			if !slices.Equal(sessions.told, want) || tc.told && got.Message == "" && !(film && tc.err == livetv.ErrProviderBusy) {
				t.Errorf("film=%v %v: told %q, answered %q", film, tc.err, sessions.told, got.Message)
			}
		}
	}
}
