package problems

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/diagnostics"
	"github.com/braedonsaunders/ether/internal/events"
)

func TestPlaybackErrorSignal(t *testing.T) {
	budget := fmt.Errorf("search: %w", fmt.Errorf("indexer %q hits budget: %w", "NZBGeek", core.ErrBudgetExhausted))
	cases := []struct {
		name    string
		err     error
		cause   string
		subject string
	}{
		{"budget names the indexer", budget, CauseIndexerLimit, "NZBGeek"},
		{"paused", &core.IndexersPausedError{Names: []string{"Geek\x00", "", "Slug"}}, CauseIndexerPaused, "Geek, Slug"},
		{"throttled", fmt.Errorf("open: %w", &core.DebridThrottleError{Provider: "Real-Debrid"}), CauseDebridThrottled, "Real-Debrid"},
		{"pinned", &core.PinnedReleaseError{Release: "Dune.2021.2160p", Reason: "missing articles"}, CausePinnedRelease, "Dune.2021.2160p"},
		{"rejected", fmt.Errorf("pick: %w", core.ErrKindCandidatesRejected), CauseNoRelease, ""},
	}
	for _, tc := range cases {
		sig, ok := PlaybackErrorSignal(tc.err)
		if !ok || sig.Cause != tc.cause || sig.Subject != tc.subject {
			t.Fatalf("%s: got %+v, %v; want %s/%q", tc.name, sig, ok, tc.cause, tc.subject)
		}
	}
	for _, kept := range []error{nil, core.ErrUnreleased, core.ErrStreamLimit, errors.New("boom")} {
		if _, ok := PlaybackErrorSignal(kept); ok {
			t.Fatalf("%v became a problem", kept)
		}
	}
}

func failedPlay(code, stage, err string) events.PlaybackSessionFailedPayload {
	p := events.PlaybackSessionFailedPayload{ReasonCode: code, Stage: stage, Error: err, SessionID: "s1", PlayID: "p1", ReleaseID: "rel-1"}
	p.TitleKey, p.TitleName = "42", "Dune"
	p.Viewer.ID, p.Viewer.Username = 7, "ana"
	p.Client.Name, p.Client.Product = "Living Room TV", "Plex for LG"
	return p
}

func TestFailedPlaySignal(t *testing.T) {
	at := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	for _, code := range []string{"unreleased", "content_rating", "access_denied", "version_unavailable", "stream_limit"} {
		if _, ok := FailedPlaySignal(failedPlay(code, "open", "refused"), at, "node-a"); ok {
			t.Fatalf("policy refusal %s became a problem", code)
		}
	}
	sig, ok := FailedPlaySignal(failedPlay("", "open", "all releases failed verification"), at, "node-a")
	if !ok || sig.Category != CategoryPlayback || sig.Cause != CausePlayFailed || sig.Subject != "42" {
		t.Fatalf("plain failure = %+v", sig)
	}
	if sig.Title != "Dune failed to start" || sig.Viewer != "ana" || sig.Details.Device != "Living Room TV" || sig.Details.App != "Plex for LG" || sig.Details.Node != "node-a" || sig.Error != "all releases failed verification" {
		t.Fatalf("plain failure facts = %+v", sig)
	}
	died, _ := FailedPlaySignal(failedPlay("", "delivery", "stream reset"), at, "")
	if died.Title != "Dune stopped while playing" {
		t.Fatalf("mid-play failure title = %q", died.Title)
	}
	limit, _ := FailedPlaySignal(failedPlay("", "open", `indexer "NZBGeek" hits budget: indexer daily budget exhausted`), at, "")
	if limit.Category != CategorySources || limit.Cause != CauseIndexerLimit || limit.Subject != "NZBGeek" || limit.Viewer != "ana" || limit.TitleName != "Dune" {
		t.Fatalf("budget failure = %+v", limit)
	}
	throttled, _ := FailedPlaySignal(failedPlay("", "open", "Real-Debrid asked Ether to slow down"), at, "")
	if throttled.Cause != CauseDebridThrottled || throttled.Subject != "Real-Debrid" {
		t.Fatalf("throttled failure = %+v", throttled)
	}
	damaged, _ := FailedPlaySignal(failedPlay("source_damaged", "open", "missing articles"), at, "")
	if damaged.Cause != CauseSourceDamaged {
		t.Fatalf("damaged = %+v", damaged)
	}
	conv, _ := FailedPlaySignal(failedPlay("video_conversion_off", "open", "needs conversion"), at, "")
	if conv.Cause != CauseVideoConversion || conv.Subject != "Living Room TV" {
		t.Fatalf("conversion = %+v", conv)
	}
}

func TestAbandonedPlaySignal(t *testing.T) {
	if _, ok := AbandonedPlaySignal(AbandonedPlay{Viewer: "Ana", Title: "Dune", Waited: 5 * time.Second}); ok {
		t.Fatal("a short wait became a problem")
	}
	sig, ok := AbandonedPlaySignal(AbandonedPlay{Viewer: "Ana", Title: "Dune", Waited: 45 * time.Second, Device: "TV"})
	if !ok || sig.Cause != CausePlayAbandoned || sig.Severity != SeverityInfo || !strings.Contains(sig.Summary, "45s") {
		t.Fatalf("abandoned = %+v", sig)
	}
}

func envelope(t *testing.T, typ string, payload any) events.Envelope {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return events.Envelope{Type: typ, Payload: raw, OccurredAt: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC), Node: "node-a"}
}

func TestEventSignal(t *testing.T) {
	sig, recovered, ok := EventSignal(envelope(t, events.EventIndexerBudgetExhausted, events.IndexerBudgetExhaustedPayload{IndexerName: "NZBGeek", Metric: "hits", Used: 100, Limit: 100}))
	if !ok || recovered || sig.Cause != CauseIndexerLimit || sig.Subject != "NZBGeek" || !strings.Contains(sig.Summary, "100 of 100") || sig.Details.Node != "node-a" {
		t.Fatalf("budget = %+v %v %v", sig, recovered, ok)
	}
	sig, _, _ = EventSignal(envelope(t, events.EventIndexerRateLimited, events.IndexerRateLimitedPayload{IndexerName: "NZBGeek", StatusCode: 429, RetryAfterMS: 60000}))
	if sig.Cause != CauseIndexerLimit || sig.Key() != limitSignal(&clock{}, "NZBGeek").Key() {
		t.Fatalf("rate limit = %+v", sig)
	}
	outage, _, _ := EventSignal(envelope(t, events.EventProviderServiceOutage, events.ProviderServiceOutagePayload{ProviderName: "Newshosting", Error: "connection refused"}))
	back, recovered, ok := EventSignal(envelope(t, events.EventProviderServiceRecovered, events.ProviderServiceRecoveredPayload{ProviderName: "Newshosting"}))
	if !ok || !recovered || back.Key() != outage.Key() || outage.Severity != SeverityError {
		t.Fatalf("outage %+v / recovery %+v", outage, back)
	}
	crash, _, _ := EventSignal(envelope(t, events.EventSystemServerCrashed, events.SystemServerCrashedPayload{Version: "0.3.35", ExitReason: "exit status 2"}))
	if crash.Category != CategoryServer || crash.Severity != SeverityCritical || crash.Error != "exit status 2" {
		t.Fatalf("crash = %+v", crash)
	}
	backup, _, _ := EventSignal(envelope(t, events.EventSystemBackupFailed, events.SystemBackupFailedPayload{Kind: "scheduled", Error: "disk full"}))
	done, recovered, _ := EventSignal(envelope(t, events.EventSystemBackupCompleted, map[string]any{}))
	if !recovered || done.Key() != backup.Key() {
		t.Fatalf("backup %+v / done %+v", backup, done)
	}
	if _, _, ok := EventSignal(envelope(t, "playback.session.started", map[string]any{})); ok {
		t.Fatal("an unrelated event became a problem")
	}
}

func TestServerErrorSignal(t *testing.T) {
	at := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	a, ok := ServerErrorSignal(LogRecord{At: at, Message: `sqlite: database is locked after 5000ms (table "state_plays")`, Component: "state"})
	if !ok || a.Category != CategoryServer || a.Severity != SeverityCritical || !strings.HasPrefix(a.Title, "Database: ") {
		t.Fatalf("database error = %+v", a)
	}
	b, _ := ServerErrorSignal(LogRecord{At: at, Message: `sqlite: database is locked after 7012ms (table "state_items")`, Component: "state"})
	if a.Key() != b.Key() {
		t.Fatalf("repeats keyed apart: %q vs %q", a.Key(), b.Key())
	}
	tr, _ := ServerErrorSignal(LogRecord{At: at, Message: "ffmpeg exited", Attrs: "code=1"})
	if !strings.HasPrefix(tr.Subject, "transcoder: ") || len(Fixes(Situation{Cause: tr.Cause, Subject: tr.Subject})) != 2 {
		t.Fatalf("transcoder = %+v", tr)
	}
	src, _ := ServerErrorSignal(LogRecord{At: at, Message: "nntp connect failed"})
	if src.Category != CategorySources {
		t.Fatalf("usenet error = %+v", src)
	}
	for _, skip := range []LogRecord{{Message: "x", Session: "s1"}, {Message: "x", Component: "problems"}, {Message: " "}} {
		if _, ok := ServerErrorSignal(skip); ok {
			t.Fatalf("%+v became a server problem", skip)
		}
	}
}

func TestLogTap(t *testing.T) {
	tap := NewLogTap()
	var got []LogRecord
	logger := slog.New(tap.Wrap(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError})))
	logger.Error("before the sink", "component", "backup")
	tap.SetSink(func(r LogRecord) { got = append(got, r) })
	logger.With("component", "cluster").WithGroup("raft").Error("leader lost", "term", 4)
	logger.Info("ignored")
	logger.Warn("kept for timelines", "session", "s1")
	if len(got) != 2 || got[0].Message != "before the sink" || got[0].Component != "backup" {
		t.Fatalf("sink records = %+v", got)
	}
	if got[1].Component != "cluster" || got[1].Attrs != "component=cluster raft.term=4" {
		t.Fatalf("grouped record = %+v", got[1])
	}
	lines := tap.Related([]string{"timelines"}, time.Now(), time.Minute, 10)
	if len(lines) != 1 || lines[0].Level != "warn" || lines[0].Attrs != "session=s1" {
		t.Fatalf("related = %+v", lines)
	}
	if lines := tap.Related([]string{"timelines"}, time.Now().Add(-time.Hour), time.Minute, 10); len(lines) != 0 {
		t.Fatalf("lines outside the window = %+v", lines)
	}
}

func TestLogTapPassesRecordsThrough(t *testing.T) {
	var out strings.Builder
	tap := NewLogTap()
	logger := slog.New(tap.Wrap(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelInfo})))
	logger.Debug("hidden")
	logger.With("component", "x").Info("shown", "k", "v")
	if strings.Contains(out.String(), "hidden") || !strings.Contains(out.String(), "component=x") || !strings.Contains(out.String(), "k=v") {
		t.Fatalf("output = %q", out.String())
	}
}

func TestAnalysisPromptIsRedacted(t *testing.T) {
	s, _, c := newTestStore(t)
	ctx := context.Background()
	sig := limitSignal(c, "NZBGeek")
	sig.Viewer, sig.TitleName = "Ana", "Dune"
	sig.Error = "GET https://api.nzbgeek.info/api?t=search&apikey=abcdef123456 from 192.168.1.20 failed: secret-token-value"
	sig.Details.Logs = []LogLine{{At: c.now(), Level: "warn", Message: "retrying ana@example.com", Attrs: "host=media.lan"}}
	sit := applySignals(t, s, sig)[0].situation
	occ, _ := s.Occurrences(ctx, sit.ID)
	d := BuildDetail(sit, occ, map[string][]PlayEntry{"p1": {{At: c.now(), Level: "info", Kind: "open", Message: "Opened stream from http://10.0.0.5:8080/x"}}}, nil)
	if len(d.Timeline) != 3 || d.Timeline[0].Type == "" {
		t.Fatalf("timeline = %+v", d.Timeline)
	}
	prompt := AnalysisPrompt(Redact(d, diagnostics.TextRedactor([]string{"secret-token-value"})))
	for _, leaked := range []string{"abcdef123456", "nzbgeek.info", "192.168.1.20", "secret-token-value", "ana@example.com", "media.lan", "10.0.0.5"} {
		if strings.Contains(prompt, leaked) {
			t.Fatalf("prompt leaks %q:\n%s", leaked, prompt)
		}
	}
	for _, kept := range []string{"Ana", "Dune", sit.Ref, "NZBGeek", "Timeline"} {
		if !strings.Contains(prompt, kept) {
			t.Fatalf("prompt lost %q:\n%s", kept, prompt)
		}
	}
	if len(prompt) > maxPromptBytes {
		t.Fatalf("prompt is %d bytes", len(prompt))
	}
}

func TestFixesCoverEveryCause(t *testing.T) {
	for _, cause := range []string{
		CausePlayFailed, CausePlayAbandoned, CauseNoRelease, CauseSourceDamaged, CausePinnedRelease, CauseVideoConversion,
		CauseTranscoderFailed, CauseStreamLimit, CauseIndexerLimit, CauseIndexerPaused, CauseIndexerOutage, CauseProviderOutage,
		CauseProviderSignIn, CauseProviderQuota, CauseDebridThrottled, CausePluginSource, CauseSourceError, CauseServerError,
		CauseCrash, CauseDatabase, CauseBackupFailed, CauseDiskLow, CauseNodeLost, CausePluginJob, CauseViewerReported,
	} {
		fixes := Fixes(Situation{Cause: cause})
		if len(fixes) == 0 || fixes[0].ID == "" {
			t.Fatalf("%s has no fix", cause)
		}
	}
	if got := Fixes(Situation{Cause: CauseProviderOutage, Subject: "Real-Debrid"}); got[0].Href != "/sources/debrid" {
		t.Fatalf("debrid outage fix = %+v", got)
	}
}

func TestBlockedReleaseSignal(t *testing.T) {
	at := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
	sig := BlockedReleaseSignal(at, "rel-9", "Dune.2021.2160p.WEB-DL", "Dune", 42, "Fake", 1, 2)
	if sig.Category != CategoryReports || sig.Cause != CauseReleaseBlocked || sig.Subject != "rel-9" || sig.Severity != SeverityInfo {
		t.Fatalf("signal = %+v", sig)
	}
	if sig.Title != "Bad release blocked: Dune" || !strings.Contains(sig.Summary, "Fake") || !strings.Contains(sig.Summary, "1 stream(s) switched") || !strings.Contains(sig.Summary, "2 stream(s) kept playing") {
		t.Fatalf("title %q summary %q", sig.Title, sig.Summary)
	}
	if got := BlockedReleaseSignal(at, "rel-9", "Dune.2021.2160p.WEB-DL", "", 0, "", 0, 0); got.Title != "Bad release blocked: Dune.2021.2160p.WEB-DL" || got.Summary != "Blocked from the console" {
		t.Fatalf("no title: %q %q", got.Title, got.Summary)
	}
}
