package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/problems"
	"github.com/braedonsaunders/ether/internal/releasereports"
)

func problemsOwnerApp(t *testing.T) (*App, func(method, path, token, body string) *httptest.ResponseRecorder) {
	t.Helper()
	a, _ := problemsOwnerAppWithReports(t)
	return a, problemsCaller(a)
}

func problemsOwnerAppWithReports(t *testing.T) (*App, func(method, path, body string) *httptest.ResponseRecorder) {
	t.Helper()
	a, reports := badReleaseOwnerApp(t)
	if a.problemsEngine() == nil {
		t.Fatal("problems engine not wired")
	}
	return a, reports
}

func problemsCaller(a *App) func(method, path, token, body string) *httptest.ResponseRecorder {
	return func(method, path, token, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://localhost/ether/api/problems"+path, strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:1000"
		r.Header.Set("Content-Type", "application/json")
		if token != "" {
			r.Header.Set("X-Plex-Token", token)
		}
		r.Header.Set("X-Ether-Request", "1")
		w := httptest.NewRecorder()
		a.Handler().ServeHTTP(w, r)
		return w
	}
}

// waitForSituations polls the store, so situations other startup logs
// may open do not get in the way.
func waitForSituations(t *testing.T, a *App, what string, q problems.Query, ok func([]problems.Situation) bool) []problems.Situation {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		list, err := a.problemsEngine().Store().List(context.Background(), q)
		if err == nil && ok(list) {
			return list
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s: %+v %v", what, list, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func one(list []problems.Situation) bool { return len(list) == 1 }

func budgetFailure() events.PlaybackSessionFailedPayload {
	p := events.PlaybackSessionFailedPayload{
		Stage: "open", SessionID: "sess-1", PlayID: "play-1", ReleaseID: "rel-9",
		Error: `indexer "NZBGeek" hits budget: indexer daily budget exhausted; GET https://api.nzbgeek.info/api?apikey=s3cretkey123`,
	}
	p.TitleKey, p.TitleName = "603", "The Matrix"
	p.Viewer.ID, p.Viewer.Username = 7, "ann"
	p.Client.Name, p.Client.Product = "Living Room TV", "Plex for LG"
	return p
}

func TestProblemsRoutesAreOwnerOnly(t *testing.T) {
	_, call := problemsOwnerApp(t)
	for _, tc := range []struct{ method, path, body string }{
		{"GET", "/", ""}, {"GET", "/P-1", ""}, {"GET", "/P-1/bundle", ""},
		{"POST", "/P-1/status", `{"status":"resolved"}`}, {"POST", "/P-1/ask", ""},
	} {
		for _, token := range []string{"", "not-a-token"} {
			if w := call(tc.method, tc.path, token, tc.body); w.Code != 401 && w.Code != 403 {
				t.Errorf("%s %s with token %q = %d, want refused", tc.method, tc.path, token, w.Code)
			}
		}
	}
	if w := call("GET", "/", "test-owner", ""); w.Code != 200 {
		t.Fatalf("owner list = %d %s", w.Code, w.Body)
	}
}

func TestProblemsFromAFailedPlayEndToEnd(t *testing.T) {
	a, call := problemsOwnerApp(t)
	ctx := context.Background()
	a.publishEvent(events.EventPlaybackSessionFailed, budgetFailure())
	sources := problems.Query{Category: problems.CategorySources, Status: problems.StatusOpen}
	found := waitForSituations(t, a, "the indexer situation", sources, one)
	if found[0].Cause != problems.CauseIndexerLimit || found[0].Subject != "NZBGeek" {
		t.Fatalf("situation = %+v", found[0])
	}
	ref := found[0].Ref
	if status := a.problemsStatus(ctx).(problems.Summary); status.Open < 1 || status.Warning < 1 {
		t.Fatalf("dashboard section = %+v", status)
	}

	// The list, with filters.
	var page problemsPage
	w := call("GET", "/?status=open&category=sources&q=nzbgeek", "test-owner", "")
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Situations) != 1 || page.Situations[0].Ref != ref {
		t.Fatalf("list = %d %s", w.Code, w.Body)
	}
	if s := page.Situations[0]; s.Affected.Viewers[0] != "ann" || s.Affected.Titles[0] != "The Matrix" || s.Affected.Devices[0] != "Living Room TV (Plex for LG)" {
		t.Fatalf("affected = %+v", s.Affected)
	}
	if w := call("GET", "/?category=reports", "test-owner", ""); !strings.Contains(w.Body.String(), `"situations":[]`) {
		t.Fatalf("reports filter = %s", w.Body)
	}
	if w := call("GET", "/?status=bogus", "test-owner", ""); w.Code != 400 {
		t.Fatalf("bad status = %d", w.Code)
	}

	// The detail: timeline, raw error, fixes.
	var d problems.Detail
	w = call("GET", "/"+ref, "test-owner", "")
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &d) != nil {
		t.Fatalf("detail = %d %s", w.Code, w.Body)
	}
	if !slices.ContainsFunc(d.Timeline, func(item problems.TimelineItem) bool {
		return item.Type == problems.ItemOccurrence && item.PlayID == "play-1" && item.Viewer == "ann"
	}) {
		t.Fatalf("timeline = %+v", d.Timeline)
	}
	if len(d.Errors) == 0 || !strings.Contains(d.Errors[0], "s3cretkey123") {
		t.Fatalf("owner detail should keep the raw error: %+v", d.Errors)
	}
	if len(d.Fixes) == 0 || d.Fixes[0].Href != "/sources/indexers" {
		t.Fatalf("fixes = %+v", d.Fixes)
	}
	if w := call("GET", "/P-999", "test-owner", ""); w.Code != 404 {
		t.Fatalf("missing ref = %d", w.Code)
	}

	// Ask Ether gets the redacted situation, viewer and title kept.
	var ask struct{ Prompt string }
	w = call("POST", "/"+ref+"/ask", "test-owner", "")
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &ask) != nil {
		t.Fatalf("ask = %d %s", w.Code, w.Body)
	}
	for _, leaked := range []string{"s3cretkey123", "api.nzbgeek.info"} {
		if strings.Contains(ask.Prompt, leaked) {
			t.Fatalf("prompt leaks %q:\n%s", leaked, ask.Prompt)
		}
	}
	for _, kept := range []string{ref, "ann", "The Matrix", "NZBGeek"} {
		if !strings.Contains(ask.Prompt, kept) {
			t.Fatalf("prompt lost %q:\n%s", kept, ask.Prompt)
		}
	}
	w = call("GET", "/"+ref+"/bundle", "test-owner", "")
	if w.Code != 200 || !strings.Contains(w.Header().Get("Content-Disposition"), "ether-problem-"+ref+".json") || strings.Contains(w.Body.String(), "s3cretkey123") {
		t.Fatalf("bundle = %d %q", w.Code, w.Header().Get("Content-Disposition"))
	}

	// Resolve, then it comes back.
	if w := call("POST", "/"+ref+"/status", "test-owner", `{"status":"resolved"}`); w.Code != 200 || !strings.Contains(w.Body.String(), `"status":"resolved"`) {
		t.Fatalf("resolve = %d %s", w.Code, w.Body)
	}
	if w := call("POST", "/"+ref+"/status", "test-owner", `{"status":"gone"}`); w.Code != 400 {
		t.Fatalf("bad status change = %d", w.Code)
	}
	waitForSituations(t, a, "the resolve", sources, func(l []problems.Situation) bool { return len(l) == 0 })
	// The viewer presses Play again: a new play, moments later.
	retry := budgetFailure()
	retry.SessionID, retry.PlayID = "sess-2", "play-2"
	a.publishEvent(events.EventPlaybackSessionFailed, retry)
	waitForSituations(t, a, "the reopen", sources, func(l []problems.Situation) bool { return len(l) == 1 && l[0].Ref == ref && l[0].Recurrences == 1 })
}

func TestPlayerErrorCarriesTheAppsProblemReference(t *testing.T) {
	a, _ := problemsOwnerApp(t)
	err := fmt.Errorf("plan: %w", fmt.Errorf("indexer %q hits budget: %w", "NZBGeek", core.ErrBudgetExhausted))
	code, _, message := frontend.PlaybackSourceProblem(err, "en")
	found := waitForSituations(t, a, "the referenced situation", problems.Query{Category: problems.CategorySources}, one)
	want := "Couldn't play this right now. The server owner can see what went wrong. Ref " + found[0].Ref
	if code != "indexer_budget_exhausted" || message != want {
		t.Fatalf("player text = (%q, %q), want %q", code, message, want)
	}
	// Asking again for the same open situation does not count it again.
	frontend.PlaybackSourceProblem(err, "de")
	if s, _ := a.problemsEngine().Store().ByKey(context.Background(), problems.Signal{Category: problems.CategorySources, Cause: problems.CauseIndexerLimit, Subject: "NZBGeek"}.Key()); s.Count != 1 {
		t.Fatalf("count = %d, want 1", s.Count)
	}
	// Viewer-actionable errors stay specific and record nothing.
	_, _, unreleased := frontend.PlaybackSourceProblem(&frontend.UnreleasedError{Title: "Dune", Date: time.Now().AddDate(0, 1, 0)}, "en")
	if strings.Contains(unreleased, "Ref ") {
		t.Fatalf("unreleased = %q", unreleased)
	}
}

func TestServerErrorLogsBecomeProblems(t *testing.T) {
	a, _ := problemsOwnerApp(t)
	a.log.Error("sqlite: database is locked after 5000ms", "component", "state")
	a.log.Error("sqlite: database is locked after 7311ms", "component", "state")
	// A play's own error is left to the playback detectors.
	a.log.Error("open failed", "component", "playback", "session", "abc")
	found := waitForSituations(t, a, "the database situation", problems.Query{Category: problems.CategoryServer, Q: "database is locked"}, func(l []problems.Situation) bool {
		return len(l) == 1 && l[0].Count == 2
	})
	if s := found[0]; s.Severity != problems.SeverityCritical || !strings.HasPrefix(s.Title, "Database: ") {
		t.Fatalf("server situation = %+v", s)
	}
	if list, _ := a.problemsEngine().Store().List(context.Background(), problems.Query{Q: "open failed"}); len(list) != 0 {
		t.Fatalf("a play's error became a server problem: %+v", list)
	}
}

func TestSourceEventsOpenAndRecoveryResolves(t *testing.T) {
	a, _ := problemsOwnerApp(t)
	a.publishEvent(events.EventIndexerServiceOutage, events.IndexerServiceOutagePayload{IndexerName: "NZBGeek", ConsecutiveFailures: 3, Error: "connection refused"})
	q := problems.Query{Category: problems.CategorySources, Q: "NZBGeek"}
	found := waitForSituations(t, a, "the outage", q, func(l []problems.Situation) bool { return len(l) == 1 && l[0].Status == problems.StatusOpen })
	if found[0].Severity != problems.SeverityError || found[0].LastError != "connection refused" {
		t.Fatalf("outage = %+v", found[0])
	}
	a.publishEvent(events.EventIndexerServiceRecovered, events.IndexerServiceRecoveredPayload{IndexerName: "NZBGeek"})
	waitForSituations(t, a, "the recovery", q, func(l []problems.Situation) bool { return len(l) == 1 && l[0].Status == problems.StatusResolved })
}

func TestViewerReportsAreAProblemKind(t *testing.T) {
	a, block := problemsOwnerAppWithReports(t)
	call := problemsCaller(a)
	ctx := context.Background()
	insertPlay(t, a, "p1", 5, "ann", "The Signal", "relA", 100)
	ann := &core.User{ID: 5, Username: "ann"}
	if _, err := (releaseReporter{a}).ReportPlay(ctx, ann, "p1", releasereports.ReasonFake, "Just a trailer"); err != nil {
		t.Fatal(err)
	}
	var page problemsPage
	w := call("GET", "/?category=reports", "test-owner", "")
	if json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Situations) != 1 {
		t.Fatalf("reports = %s", w.Body)
	}
	s := page.Situations[0]
	if s.Subject != "relA" || s.Affected.Viewers[0] != "ann" || !strings.Contains(s.Summary, "Just a trailer") {
		t.Fatalf("report situation = %+v", s)
	}
	// Resolving it on the Problems page closes the reports.
	if w := call("POST", "/"+s.Ref+"/status", "test-owner", `{"status":"resolved"}`); w.Code != 200 {
		t.Fatalf("resolve = %d %s", w.Code, w.Body)
	}
	if n, _ := a.releaseReports().OpenCount(ctx); n != 0 {
		t.Fatalf("open reports after resolving = %d", n)
	}
	// Dismissing from the old route resolves a new one.
	if _, err := (releaseReporter{a}).ReportPlay(ctx, ann, "p1", releasereports.ReasonBroken, ""); err != nil {
		t.Fatal(err)
	}
	reopened, _ := a.problemsEngine().Store().Get(ctx, s.ID)
	if reopened.Status != problems.StatusOpen || reopened.Recurrences != 1 {
		t.Fatalf("report came back = %+v", reopened)
	}
	if w := block("POST", "reports/dismiss", `{"releaseId":"relA"}`); w.Code != 200 {
		t.Fatalf("dismiss = %d %s", w.Code, w.Body)
	}
	if got, _ := a.problemsEngine().Store().Get(ctx, s.ID); got.Status != problems.StatusResolved {
		t.Fatalf("after dismiss = %+v", got)
	}
}
