package silo

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func siloProblem(t *testing.T, err error) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	w := httptest.NewRecorder()
	if !writePlaybackSourceProblem(w, err, "en") {
		t.Fatalf("%v was not a playback source problem", err)
	}
	var body map[string]any
	if decodeErr := json.Unmarshal(w.Body.Bytes(), &body); decodeErr != nil {
		t.Fatal(decodeErr)
	}
	return w, body
}

func TestSiloSourceFailureShowsTheProblemReference(t *testing.T) {
	frontend.SetProblemReferencer(func(error) string { return "P-12" })
	t.Cleanup(func() { frontend.SetProblemReferencer(nil) })
	want := "Couldn't play this right now. The server owner can see what went wrong. Ref P-12"
	for code, err := range map[string]error{
		"indexer_budget_exhausted": fmt.Errorf("indexer %q hits budget: %w", "NZBGeek", core.ErrBudgetExhausted),
		"debrid_throttled":         &core.DebridThrottleError{Provider: "Real-Debrid"},
		"releases_rejected":        core.ErrKindCandidatesRejected,
	} {
		w, body := siloProblem(t, err)
		if w.Header().Get("X-Ether-Media-Error") != code || body["title"] != want || body["detail"] != nil {
			t.Fatalf("%s = %q %v", code, w.Header().Get("X-Ether-Media-Error"), body)
		}
	}
	w, body := siloProblem(t, &frontend.UnreleasedError{Title: "Dune", Date: time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)})
	if title, _ := body["title"].(string); w.Header().Get("X-Ether-Media-Error") != "title_unreleased" || !strings.Contains(title, "Dune") {
		t.Fatalf("unreleased = %v, want the specific text", body)
	}
	_, body = siloProblem(t, &core.ServerStreamLimitError{Limit: 2, UsenetConnectionsPerStream: 10})
	if title, _ := body["title"].(string); !strings.Contains(title, "Usenet") || body["status"] != float64(http.StatusTooManyRequests) {
		t.Fatalf("usenet limit = %v, want the specific text", body)
	}
}
