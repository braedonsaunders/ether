package frontend

import (
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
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
		message string
	}{
		{err: &core.IndexerBudgetError{Names: []string{"PrivateSource"}, Cause: core.ErrBudgetExhausted}, status: 429},
		{err: &core.IndexersPausedError{Names: []string{"PrivateSource"}}, status: 503},
		{err: &core.DebridThrottleError{Provider: "PrivateSource"}, status: 429},
		{err: assumedWait(), status: 503},
		{err: &core.PinnedReleaseError{Release: "PrivateSource", Reason: "private diagnostics"}, status: 422, version: true},
		{err: &core.PickedVersionError{Uncached: true}, status: 409, version: true},
		{err: core.ErrReleaseIdentity, status: 422, message: core.CopyTitleMismatchMessage},
		{err: &core.UncachedError{Err: core.ErrNotCached}, status: 404, message: core.CopyNotReadyMessage},
		{err: &core.SourcesError{Profile: "PrivateSource", Nobody: true}, status: 404, message: core.SourcesViewerMessage},
		{err: &core.SourcesError{Profile: "PrivateSource"}, status: 404, message: core.SourcesViewerMessage},
		{err: core.ErrDebridAddPaced, status: 503, message: core.CopyCheckTimeoutMessage},
		{err: core.ErrKindCandidatesRejected, status: 422},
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
			if tc.message != "" {
				expected = rowtext.Label(tc.message).Render(locale, tc.message)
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

// assumedWait is a source that refused without a time: no message may name one.
func assumedWait() error {
	var earliest core.EarliestSourceCooldown
	earliest.Add(&core.DebridThrottleError{Provider: "PrivateSource", Until: time.Now().Add(time.Hour), Assumed: true})
	return earliest.Failure()
}

func TestPlaybackPausedLimitMessageLocales(t *testing.T) {
	languages := []string{
		"en", "de", "es", "fr", "it", "ja", "ko", "nl", "nb", "pl",
		"pt-BR", "ru", "sv", "tr", "uk", "zh-CN", "zh-TW", "da", "fi", "cs",
	}
	en := PlaybackPausedLimitMessage(20*time.Minute, "en")
	if en != "Playback was paused for more than 20 minutes, so it was stopped." {
		t.Fatalf("en pause limit message = %q", en)
	}
	for _, locale := range languages[1:] {
		got := PlaybackPausedLimitMessage(20*time.Minute, locale)
		if got == "" || got == en || !strings.Contains(got, "20") || strings.Contains(got, "{minutes}") {
			t.Errorf("%s pause limit message = %q", locale, got)
		}
	}
	if got := PlaybackPausedLimitMessage(30*time.Second, "en"); !strings.Contains(got, " 1 ") {
		t.Fatalf("sub-minute pause limit message = %q, want clamped to 1 minute", got)
	}
}

func TestAppConnectionLimitWording(t *testing.T) {
	for _, row := range []struct {
		name                    string
		err                     error
		language, message, code string
	}{
		{"viewer", &core.ViewerStreamLimitError{Viewer: "Fixture Viewer", InUse: 1, Limit: 1},
			"en", PlaybackStreamLimitMessage("en"), PlaybackCapacityCode},
		{"viewer localized", errors.Join(errors.New("private diagnostics"), &core.ViewerStreamLimitError{InUse: 1, Limit: 1}),
			"fr", PlaybackStreamLimitMessage("fr"), PlaybackCapacityCode},
		{"app or device", core.ErrStreamLimit, "en", "Playback unavailable", ""},
		{"server", &core.ServerStreamLimitError{Limit: 1}, "en", "Playback unavailable", ""},
	} {
		t.Run(row.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r := httptest.NewRequest("GET", "/movie/example", nil)
			r.Header.Set("Accept-Language", row.language)
			WriteAppConnectionError(w, r, row.err)
			if w.Code != 429 || strings.TrimSpace(w.Body.String()) != row.message || w.Header().Get("X-Ether-Media-Error") != row.code {
				t.Fatalf("app connection limit: %d %v %s", w.Code, w.Header(), w.Body.String())
			}
		})
	}
	t.Run("TV provider", func(t *testing.T) {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "/movie/example", nil)
		r.Header.Set("Accept-Language", "en")
		WriteAppConnectionError(w, r, &core.ProviderConnectionCapError{Provider: "Fixture TV", Max: 1})
		const message = "All connections of this TV source are in use. Try again when one is free."
		if w.Code != 503 || strings.TrimSpace(w.Body.String()) != message ||
			w.Header().Get("X-Ether-Media-Error") != "provider_busy" || w.Header().Get("Retry-After") != "5" {
			t.Fatalf("TV provider limit: %d %v %s", w.Code, w.Header(), w.Body.String())
		}
	})
}
