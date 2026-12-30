package mediabrowser

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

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
