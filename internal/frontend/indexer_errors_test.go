package frontend

import (
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestViewerPlaybackErrorsKeepDiagnosticsPrivate(t *testing.T) {
	languages := []string{
		"en", "de", "es", "fr", "it", "ja", "ko", "nl", "nb", "pl",
		"pt-BR", "ru", "sv", "tr", "uk", "zh-CN", "zh-TW", "da", "fi", "cs",
	}
	if len(viewerPlaybackText) != len(languages) {
		t.Fatalf("viewer messages cover %d locales", len(viewerPlaybackText))
	}
	cases := []struct {
		err     error
		status  int
		version bool
	}{
		{&core.IndexerBudgetError{Names: []string{"PrivateSource"}, Cause: core.ErrBudgetExhausted}, 429, false},
		{&core.IndexersPausedError{Names: []string{"PrivateSource"}}, 503, false},
		{&core.DebridThrottleError{Provider: "PrivateSource"}, 429, false},
		{&core.PinnedReleaseError{Release: "PrivateSource", Reason: "private diagnostics"}, 422, true},
		{&core.PickedVersionError{Uncached: true}, 409, true},
		{core.ErrReleaseIdentity, 422, true},
		{core.ErrKindCandidatesRejected, 422, false},
	}
	for i, locale := range languages {
		code, status, message := PlaybackSourceProblem(&core.ServerStreamLimitError{Limit: 10, UsenetConnectionsPerStream: 30}, locale)
		if code != PlaybackCapacityCode || status != 429 || message != viewerPlaybackText[i].streamLimit || message == viewerPlaybackText[i].unavailable {
			t.Errorf("%s stream cap: got %s %d %q", locale, code, status, message)
		}
		for _, tc := range cases {
			_, status, got := PlaybackSourceProblem(tc.err, locale)
			expected := viewerPlaybackText[i].unavailable
			if tc.version {
				expected = viewerPlaybackText[i].version
			}
			if status != tc.status || got != expected {
				t.Errorf("%s %T: got %d %q, want %d %q", locale, tc.err, status, got, tc.status, expected)
			}
		}
	}
	w := httptest.NewRecorder()
	err := errors.Join(core.ErrKindCandidatesRejected, errors.New("private token=secret"))
	if !WritePlaybackSourceProblem(w, err, "en") || strings.TrimSpace(w.Body.String()) != PlaybackUnavailableMessage("en") {
		t.Fatalf("unexpected playback error: %q", w.Body.String())
	}
}
