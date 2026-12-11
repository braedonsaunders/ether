package vela

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type detailedPluginRejection struct{ reason core.PlaybackRejectionReason }

func (e *detailedPluginRejection) Error() string { return core.ErrKindCandidatesRejected.Error() }
func (e *detailedPluginRejection) Unwrap() error { return core.ErrKindCandidatesRejected }
func (e *detailedPluginRejection) PlaybackProblemReason() core.PlaybackRejectionReason {
	return e.reason
}

type velaError struct {
	Code, Message, Detail string
}

func velaFail(t *testing.T, err error) (int, velaError) {
	t.Helper()
	w := httptest.NewRecorder()
	fail(w, err, httptest.NewRequest(http.MethodPost, "/vela/v0/play", nil))
	var body struct{ Error velaError }
	if decodeErr := json.Unmarshal(w.Body.Bytes(), &body); decodeErr != nil {
		t.Fatal(decodeErr)
	}
	return w.Code, body.Error
}

func TestVelaSourceFailureShowsTheProblemReference(t *testing.T) {
	frontend.SetProblemReferencer(func(error) string { return "P-12" })
	t.Cleanup(func() { frontend.SetProblemReferencer(nil) })
	status, got := velaFail(t, &detailedPluginRejection{reason: core.PlaybackRejectionSceneDateMismatch})
	if status != http.StatusUnprocessableEntity || got.Code != "releases_rejected" ||
		got.Message != "Couldn't play this right now. The server owner can see what went wrong. Ref P-12" || got.Detail != "" {
		t.Fatalf("Vela rejection = %d %+v", status, got)
	}
	status, got = velaFail(t, &core.DebridThrottleError{Provider: "Real-Debrid"})
	if status != http.StatusTooManyRequests || got.Code != "debrid_throttled" || strings.Contains(got.Message, "Real-Debrid") || !strings.HasSuffix(got.Message, "Ref P-12") {
		t.Fatalf("Vela throttle = %d %+v", status, got)
	}
	_, got = velaFail(t, &frontend.UnreleasedError{Title: "Dune", Date: time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)})
	if got.Code != "title_unreleased" || !strings.Contains(got.Message, "Dune") {
		t.Fatalf("Vela unreleased = %+v, want the specific text", got)
	}
	_, got = velaFail(t, &core.PickedVersionError{Uncached: true})
	if got.Code != "version_unavailable" || strings.Contains(got.Message, "server owner") {
		t.Fatalf("Vela picked version = %+v, want the specific text", got)
	}
}
