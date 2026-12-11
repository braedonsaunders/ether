package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/diagnostics"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"github.com/braedonsaunders/ether/internal/notify"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/problems"
	"github.com/braedonsaunders/ether/internal/releasereports"
	"github.com/braedonsaunders/ether/internal/updater"
)

// Problems: the owner's list of what went wrong (problems package). This
// node feeds it from its own events, its plays and its error log; events
// relayed from other cluster nodes are left to the node that raised them,
// so each lands once in the shared database.

// problemEventTypes are the domain events that open or clear situations.
var problemEventTypes = []string{
	events.EventPlaybackSessionFailed,
	events.EventIndexerBudgetExhausted, events.EventIndexerRateLimited,
	events.EventIndexerServiceOutage, events.EventIndexerServiceRecovered,
	events.EventProviderServiceOutage, events.EventProviderServiceRecovered,
	events.EventProviderAuthRejected, events.EventProviderQuotaExhausted,
	events.EventPluginHealthDegraded, events.EventPluginHealthRecovered, events.EventPluginJobFailed,
	events.EventSystemBackupFailed, events.EventSystemBackupCompleted, events.EventSystemServerCrashed, events.EventSystemDiskLow,
	events.EventClusterDatabaseUnavailable, events.EventClusterDatabaseRecovered, events.EventClusterNodeLost,
}

// problemsEngine returns the engine, or nil on a node that does not run it.
func (a *App) problemsEngine() *problems.Engine {
	if a == nil {
		return nil
	}
	return a.problemsEng
}

// wireProblems starts the engine and its detectors.
func (a *App) wireProblems() {
	if a.db == nil || a.problemsEng != nil {
		return
	}
	var closing, publishing atomic.Bool
	eng := problems.NewEngine(problems.Options{
		Store:  problems.NewStore(a.db, nil),
		Logger: a.log,
		Logs:   a.problemsTap,
		OnOpened: func(s problems.Situation, reopened bool) {
			// Off the caller's path: a player may be waiting on its reference.
			if !closing.Load() {
				a.background.start(func(context.Context) { a.onProblemOpened(s, reopened) })
			}
		},
		OnChange: func() {
			// Coalesced and off the caller's path.
			if closing.Load() || !publishing.CompareAndSwap(false, true) {
				return
			}
			a.background.start(func(context.Context) {
				publishing.Store(false)
				a.publishDashboard()
			})
		},
	})
	a.problemsEng = eng
	eng.Start()

	// Error records in the server log.
	tap := a.problemsTap
	tap.SetSink(func(rec problems.LogRecord) {
		if sig, ok := problems.ServerErrorSignal(rec); ok {
			eng.Observe(sig)
		}
	})
	// A player about to show the generic text asks for its reference.
	removeReferencer := frontend.SetProblemReferencer(func(err error) string {
		sig, ok := problems.PlaybackErrorSignal(err)
		if !ok {
			return ""
		}
		return eng.Ref(context.Background(), sig)
	})
	stops := []func(){removeReferencer, func() { tap.SetSink(nil) }}

	// Failed plays, source trouble and server events.
	if a.eventBus != nil {
		// Each node counts its own events; a cluster names the node by its
		// name, and a single server names none.
		var self, nodeName string
		if a.cluster != nil {
			node := a.cluster.Self()
			self = node.ID
			if a.clustered() {
				nodeName = cmp.Or(node.Name, node.ID)
			}
		}
		ctx, cancel := context.WithCancel(context.Background())
		sub := a.eventBus.SubscribeFunc(ctx, events.SubscriptionOptions{Name: "problems", Buffer: 512, Patterns: problemEventTypes}, func(ctx context.Context, ev events.Envelope) {
			if self != "" && ev.Node != "" && ev.Node != self {
				return
			}
			observeProblemEvent(ctx, eng, ev, nodeName)
		})
		stops = append(stops, func() {
			sub.Unsubscribe()
			sub.Wait()
			cancel()
		})
	}
	// Plays a viewer gave up on before the picture came up.
	if a.playback != nil {
		stops = append(stops, a.playback.Subscribe(func(ev playback.Event) {
			if sig, ok := abandonedPlaySignal(ev); ok {
				eng.Observe(sig)
			}
		}))
	}
	a.background.start(a.backfillReportProblems)
	a.closers = append(a.closers, func() {
		closing.Store(true)
		for _, stop := range stops {
			stop()
		}
		eng.Close()
	})
}

// observeProblemEvent hands one domain event to the engine.
// node names the server in a cluster, or is "".
func observeProblemEvent(ctx context.Context, eng *problems.Engine, ev events.Envelope, node string) {
	if ev.Type == events.EventPlaybackSessionFailed {
		p, err := events.DecodePayload[events.PlaybackSessionFailedPayload](ev)
		if err != nil {
			return
		}
		if sig, ok := problems.FailedPlaySignal(p, ev.OccurredAt, node); ok {
			eng.Observe(sig)
		}
		return
	}
	// Source and server events are few and may be followed at once by their
	// recovery, so they are written before the next event is handled.
	sig, recovered, ok := problems.EventSignal(ev)
	sig.Details.Node = node
	switch {
	case !ok:
	case recovered:
		eng.Recovered(ctx, sig)
	default:
		eng.Record(ctx, sig)
	}
}

// abandonedPlaySignal reports a play the viewer left before the picture
// came up (playback's "attempt" event ending in a cancel).
func abandonedPlaySignal(ev playback.Event) (problems.Signal, bool) {
	s := ev.Session
	if ev.Kind != "attempt" || s == nil || s.Experience == nil || s.Experience.AttemptMS == nil || !strings.Contains(ev.Error, context.Canceled.Error()) {
		return problems.Signal{}, false
	}
	return problems.AbandonedPlaySignal(problems.AbandonedPlay{
		At: ev.At, ViewerID: s.UserID, Viewer: s.Username, Title: s.TitleName, RatingKey: int64(s.Key),
		Device:    cmp.Or(s.Client.DeviceName, s.Client.Device, s.Client.Platform),
		App:       s.Client.Product,
		SessionID: s.ID,
		Waited:    time.Duration(*s.Experience.AttemptMS) * time.Millisecond,
	})
}

// backfillReportProblems puts open viewer reports from before Problems
// existed on the Problems page, once.
func (a *App) backfillReportProblems(ctx context.Context) {
	eng, reports := a.problemsEngine(), a.releaseReports()
	if eng == nil || reports == nil {
		return
	}
	groups, err := reports.OpenGroups(ctx)
	if err != nil {
		return
	}
	for _, g := range groups {
		key := reportSignal(g.Reports[0]).Key()
		if _, err := eng.Store().ByKey(ctx, key); !errors.Is(err, problems.ErrNotFound) {
			continue
		}
		for i := len(g.Reports) - 1; i >= 0; i-- {
			eng.Observe(reportSignal(g.Reports[i]))
		}
	}
}

func reportSignal(rep releasereports.Report) problems.Signal {
	return problems.ReportSignal(rep.CreatedAt, rep.UserID, rep.Username, rep.ReleaseID, rep.ReleaseName, rep.Title, rep.RatingKey, releasereports.ReasonLabel(rep.Reason), rep.Note)
}

// recordReportProblem files a viewer's report on the Problems page and
// returns its reference.
func (a *App) recordReportProblem(ctx context.Context, rep releasereports.Report) string {
	return a.problemsEngine().Record(ctx, reportSignal(rep))
}

// resolveReportProblem resolves the report situation for a release once
// its reports are closed (blocked or dismissed).
func (a *App) resolveReportProblem(ctx context.Context, releaseID string) {
	a.problemsEngine().Recovered(ctx, problems.Signal{Category: problems.CategoryReports, Cause: problems.CauseViewerReported, Subject: releaseID})
}

// problemsLink is the absolute console address of a situation, the
// Problems page when ref is empty, or "" when the public address is unknown.
func problemsLink(ref string) string {
	base := strings.TrimRight(config.EnvPublicURL(), "/")
	if base == "" {
		return ""
	}
	if ref == "" {
		return base + "/ether/problems"
	}
	return base + "/ether/problems/" + ref
}

// onProblemOpened tells the owner about a new situation, or one that came
// back. Viewer reports have their own notification.
func (a *App) onProblemOpened(s problems.Situation, reopened bool) {
	if s.Category == problems.CategoryReports {
		return
	}
	link := problemsLink(s.Ref)
	a.publishEvent(events.EventSystemProblemOpened, events.SystemProblemOpenedPayload{
		Ref: s.Ref, Title: s.Title, Category: s.Category, Cause: s.Cause, Severity: s.Severity,
		Count: s.Count, Reopened: reopened, Summary: s.Summary, LinkURL: link,
	}, events.WithSource("problems"))
	if a.notifications == nil {
		return
	}
	title := "New problem"
	if reopened {
		title = "A problem came back"
	}
	msg := s.Title + "."
	if s.Summary != "" && !strings.EqualFold(s.Summary, s.Title) {
		msg += " " + s.Summary + "."
	}
	msg += " Look into it on the Problems page (" + s.Ref + ")."
	ev := notify.Event{
		Kind: "problem.opened", Title: title, Message: msg, LinkURL: link,
		Fields: []notify.EmbedField{{Name: "Severity", Value: s.Severity, Inline: true}, {Name: "Reference", Value: s.Ref, Inline: true}},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := a.notifications.Emit(ctx, ev); err != nil {
		a.log.Warn("notify problem", "ref", s.Ref, "err", err)
	}
}

// problemsStatus is the dashboard section behind the Problems badge, the
// Overview card and the Health row.
func (a *App) problemsStatus(context.Context) any {
	return a.problemsEngine().Summary()
}

// problemRedactor masks what a support report masks: secrets the server
// holds, credentials, addresses and host names.
func (a *App) problemRedactor() func(string) string {
	return diagnostics.TextRedactor(supportSecrets(a.cfg.Read()))
}

// problemsHandler is mounted behind the owner API's authentication and
// CSRF guard at /api/problems.
func (a *App) problemsHandler() http.Handler {
	mux := &route.Mux{}
	mux.HandleFunc("GET /{$}", a.serveProblems)
	mux.HandleFunc("GET /{ref}", a.serveProblem)
	mux.HandleFunc("POST /{ref}/status", a.serveProblemStatus)
	mux.HandleFunc("POST /{ref}/ask", a.serveProblemAsk)
	mux.HandleFunc("GET /{ref}/bundle", a.serveProblemBundle)
	return mux
}

type problemsPage struct {
	Situations []problems.Situation `json:"situations"`
	Summary    problems.Summary     `json:"summary"`
}

func problemError(w http.ResponseWriter, status int, code, message string) {
	libJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}

func (a *App) serveProblems(w http.ResponseWriter, r *http.Request) {
	eng := a.problemsEngine()
	if eng == nil {
		libJSON(w, http.StatusOK, problemsPage{Situations: []problems.Situation{}, Summary: problems.Summary{Recent: []problems.Brief{}}})
		return
	}
	q := r.URL.Query()
	query := problems.Query{Status: q.Get("status"), Category: q.Get("category"), Severity: q.Get("severity"), Q: q.Get("q")}
	switch query.Status {
	case "", problems.StatusOpen, problems.StatusResolved, problems.StatusMuted:
	case "all":
		query.Status = ""
	default:
		problemError(w, http.StatusBadRequest, "invalid", "Unknown status.")
		return
	}
	if hours, err := strconv.Atoi(q.Get("hours")); err == nil && hours > 0 {
		query.Since = time.Now().Add(-time.Duration(hours) * time.Hour)
	}
	if limit, err := strconv.Atoi(q.Get("limit")); err == nil {
		query.Limit = limit
	}
	list, err := eng.Store().List(r.Context(), query)
	if err != nil {
		problemError(w, http.StatusInternalServerError, "problems", "Problems couldn't be read.")
		return
	}
	if list == nil {
		list = []problems.Situation{}
	}
	libJSON(w, http.StatusOK, problemsPage{Situations: list, Summary: eng.Summary()})
}

// problemDetail builds a situation's page, with the timelines of the
// last few plays it names.
func (a *App) problemDetail(ctx context.Context, ref string) (problems.Detail, error) {
	eng := a.problemsEngine()
	id, ok := problems.ParseRef(ref)
	if eng == nil || !ok {
		return problems.Detail{}, problems.ErrNotFound
	}
	sit, err := eng.Store().Get(ctx, id)
	if err != nil {
		return problems.Detail{}, err
	}
	occ, err := eng.Store().Occurrences(ctx, id)
	if err != nil {
		return problems.Detail{}, err
	}
	related, err := eng.Store().Related(ctx, id)
	if err != nil {
		return problems.Detail{}, err
	}
	plays := map[string][]problems.PlayEntry{}
	if a.stats != nil {
		for _, playID := range problems.PlayIDs(occ, 3) {
			tl, err := a.stats.PlayTimeline(ctx, playID)
			if err != nil || tl == nil {
				continue
			}
			entries := make([]problems.PlayEntry, 0, len(tl.Entries))
			for _, e := range tl.Entries {
				entries = append(entries, problems.PlayEntry{At: time.UnixMilli(e.AtMS).UTC(), Level: e.Level, Kind: e.Kind, Message: e.Message, Detail: e.Detail})
			}
			plays[playID] = entries
		}
	}
	return problems.BuildDetail(sit, occ, plays, related), nil
}

func (a *App) serveProblem(w http.ResponseWriter, r *http.Request) {
	d, err := a.problemDetail(r.Context(), r.PathValue("ref"))
	if errors.Is(err, problems.ErrNotFound) {
		problemError(w, http.StatusNotFound, "not_found", "No problem has that reference.")
		return
	}
	if err != nil {
		problemError(w, http.StatusInternalServerError, "problems", "The problem couldn't be read.")
		return
	}
	libJSON(w, http.StatusOK, d)
}

func (a *App) serveProblemStatus(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Status string `json:"status"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	dec.DisallowUnknownFields()
	eng := a.problemsEngine()
	id, ok := problems.ParseRef(r.PathValue("ref"))
	if dec.Decode(&body) != nil || !ok || eng == nil {
		problemError(w, http.StatusBadRequest, "invalid", "Choose a problem and a status.")
		return
	}
	sit, err := eng.SetStatus(r.Context(), id, body.Status)
	switch {
	case errors.Is(err, problems.ErrNotFound):
		problemError(w, http.StatusNotFound, "not_found", "No problem has that reference.")
		return
	case errors.Is(err, problems.ErrInvalidStatus):
		problemError(w, http.StatusBadRequest, "invalid", "Unknown status.")
		return
	case err != nil:
		problemError(w, http.StatusInternalServerError, "problems", "The problem couldn't be updated.")
		return
	}
	// Resolving a viewer report closes the reports behind it.
	if sit.Category == problems.CategoryReports && sit.Status == problems.StatusResolved && sit.Subject != "" {
		if store := a.releaseReports(); store != nil {
			if _, err := store.Resolve(r.Context(), sit.Subject, releasereports.StatusDismissed); err != nil {
				a.log.Warn("problems: close reports", "release", sit.Subject, "err", err)
			}
		}
	}
	a.publishDashboard()
	libJSON(w, http.StatusOK, sit)
}

// serveProblemAsk returns the redacted analysis prompt the console sends
// to Ask Ether. Nothing leaves the server until the owner asks.
func (a *App) serveProblemAsk(w http.ResponseWriter, r *http.Request) {
	d, err := a.problemDetail(r.Context(), r.PathValue("ref"))
	if errors.Is(err, problems.ErrNotFound) {
		problemError(w, http.StatusNotFound, "not_found", "No problem has that reference.")
		return
	}
	if err != nil {
		problemError(w, http.StatusInternalServerError, "problems", "The problem couldn't be read.")
		return
	}
	libJSON(w, http.StatusOK, map[string]string{"prompt": problems.AnalysisPrompt(problems.Redact(d, a.problemRedactor()))})
}

type problemBundle struct {
	Generated time.Time        `json:"generated"`
	Version   string           `json:"version"`
	Commit    string           `json:"commit,omitempty"`
	Note      string           `json:"note"`
	Problem   problems.Detail  `json:"problem"`
	Summary   problems.Summary `json:"summary"`
}

// serveProblemBundle downloads a situation with the same redaction.
func (a *App) serveProblemBundle(w http.ResponseWriter, r *http.Request) {
	d, err := a.problemDetail(r.Context(), r.PathValue("ref"))
	if errors.Is(err, problems.ErrNotFound) {
		problemError(w, http.StatusNotFound, "not_found", "No problem has that reference.")
		return
	}
	if err != nil {
		problemError(w, http.StatusInternalServerError, "problems", "The problem couldn't be read.")
		return
	}
	b := problemBundle{
		Generated: time.Now().UTC(), Version: a.opts.Version, Commit: updater.Commit,
		Note:    "Secrets, addresses and host names are masked. Viewer names and titles are kept.",
		Problem: problems.Redact(d, a.problemRedactor()),
		Summary: a.problemsEngine().Summary(),
	}
	w.Header().Set("Content-Disposition", `attachment; filename="ether-problem-`+d.Situation.Ref+`.json"`)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(b)
}
