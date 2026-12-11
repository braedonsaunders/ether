package frontend

import (
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type detailedRejection struct{ reason core.PlaybackRejectionReason }

func (e *detailedRejection) Error() string                                       { return core.ErrKindCandidatesRejected.Error() }
func (e *detailedRejection) Unwrap() error                                       { return core.ErrKindCandidatesRejected }
func (e *detailedRejection) PlaybackProblemReason() core.PlaybackRejectionReason { return e.reason }

var playbackLanguages = []string{
	"en", "de", "es", "fr", "it", "ja", "ko", "nl", "nb", "pl",
	"pt-BR", "ru", "sv", "tr", "uk", "zh-CN", "zh-TW", "da", "fi", "cs",
}

// genericSourceErrors are the source failures only the owner can fix.
var genericSourceErrors = map[string]error{
	"indexer_paused":           &core.IndexersPausedError{Names: []string{"NZBGeek"}},
	"debrid_throttled":         fmt.Errorf("open: %w", &core.DebridThrottleError{Provider: "Real-Debrid"}),
	"indexer_budget_exhausted": fmt.Errorf("indexer %q hits budget: %w", "NZBGeek", core.ErrBudgetExhausted),
	"releases_rejected":        core.ErrKindCandidatesRejected,
	"pinned_release_failed":    &core.PinnedReleaseError{Release: "Dune.2021.2160p", Reason: "missing articles"},
}

func TestSourceFailuresShowTheGenericMessageInEveryLocale(t *testing.T) {
	if len(genericProblemText) != len(playbackLanguages) {
		t.Fatalf("generic text has %d locales, want %d", len(genericProblemText), len(playbackLanguages))
	}
	for wantCode, err := range genericSourceErrors {
		for locale, language := range playbackLanguages {
			code, _, message := PlaybackSourceProblem(err, language)
			if code != wantCode || message != genericProblemText[locale].message {
				t.Errorf("%s in %s = (%q, %q), want the generic message", wantCode, language, code, message)
			}
			for _, leak := range []string{"NZBGeek", "Real-Debrid", "Dune", "missing articles"} {
				if strings.Contains(message, leak) {
					t.Errorf("%s in %s names %q", wantCode, language, leak)
				}
			}
		}
	}
	_, _, en := PlaybackSourceProblem(core.ErrKindCandidatesRejected, "en-US")
	if en != "Couldn't play this right now. The server owner can see what went wrong." {
		t.Fatalf("English = %q", en)
	}
}

func TestSourceFailuresCarryTheProblemReference(t *testing.T) {
	calls := 0
	SetProblemReferencer(func(error) string {
		calls++
		return "P-12"
	})
	t.Cleanup(func() { SetProblemReferencer(nil) })
	want := map[string]string{
		"en":    "Couldn't play this right now. The server owner can see what went wrong. Ref P-12",
		"de":    "Das kann gerade nicht abgespielt werden. Der Serverbetreiber kann sehen, was schiefgelaufen ist. Ref. P-12",
		"ru":    "Сейчас это не удаётся воспроизвести. Владелец сервера может посмотреть, что пошло не так. Код P-12",
		"zh-CN": "暂时无法播放。服务器所有者可以查看出了什么问题。 参考编号 P-12",
	}
	for language, text := range want {
		for code, err := range genericSourceErrors {
			if _, _, got := PlaybackSourceProblem(err, language); got != text {
				t.Errorf("%s in %s = %q, want %q", code, language, got, text)
			}
		}
	}
	for locale := range playbackLanguages {
		if strings.Count(genericProblemText[locale].ref, "%s") != 1 {
			t.Fatalf("locale %d reference format %q", locale, genericProblemText[locale].ref)
		}
	}
	calls = 0
	w := httptest.NewRecorder()
	if !WritePlaybackSourceProblem(w, genericSourceErrors["indexer_budget_exhausted"], "en") ||
		w.Header().Get("X-Ether-Media-Error") != "indexer_budget_exhausted" || w.Code != 429 ||
		strings.TrimSpace(w.Body.String()) != want["en"] {
		t.Fatalf("written = %d %q %q", w.Code, w.Header().Get("X-Ether-Media-Error"), w.Body.String())
	}
	if calls != 1 {
		t.Fatalf("referencer ran %d times, want once", calls)
	}
}

func TestViewerActionableProblemsStaySpecific(t *testing.T) {
	calls := 0
	SetProblemReferencer(func(error) string {
		calls++
		return "P-1"
	})
	t.Cleanup(func() { SetProblemReferencer(nil) })
	date := time.Date(2026, 11, 21, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		err  error
		code string
		want string
	}{
		{&UnreleasedError{Title: "Wicked: For Good", Date: date}, "title_unreleased", "Wicked: For Good"},
		{&core.PickedVersionError{Uncached: true}, "version_unavailable", "Pick another version."},
		{&core.ServerStreamLimitError{Limit: 2, UsenetConnectionsPerStream: 10}, "usenet_stream_limit", "Usenet"},
	}
	for _, tc := range cases {
		code, _, message := PlaybackSourceProblem(tc.err, "en")
		if code != tc.code || !strings.Contains(message, tc.want) || strings.Contains(message, "server owner") {
			t.Errorf("%T = (%q, %q), want %s naming %q", tc.err, code, message, tc.code, tc.want)
		}
		if IsGenericPlaybackProblem(code) {
			t.Errorf("%s is treated as generic", code)
		}
	}
	if calls != 0 {
		t.Fatalf("referencer ran %d times for specific problems", calls)
	}
}

func TestGenericProblemsCarryNoDetail(t *testing.T) {
	err := &detailedRejection{reason: core.PlaybackRejectionSceneDateMismatch}
	if got := PlaybackSourceProblemText(err, "en"); got != genericProblemText[0].message {
		t.Fatalf("detailed rejection text = %q", got)
	}
	if got := PlaybackProblemDetail(err); got != "No indexed release matched this scene's date." {
		t.Fatalf("detail = %q", got)
	}
	plain := errors.New("No indexed release matched this scene's date with token=secret")
	if got := PlaybackProblemDetail(plain); got != "" {
		t.Fatalf("untyped error text became client detail: %q", got)
	}
	unknown := &detailedRejection{reason: core.PlaybackRejectionReason(255)}
	if got := PlaybackProblemDetail(unknown); got != "" {
		t.Fatalf("unknown reason became client detail: %q", got)
	}
	w := httptest.NewRecorder()
	if !WritePlaybackSourceProblem(w, err, "en") || strings.TrimSpace(w.Body.String()) != genericProblemText[0].message {
		t.Fatalf("single-line source problem = %q", w.Body.String())
	}
}
