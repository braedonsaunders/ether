package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/auditlog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"github.com/braedonsaunders/ether/internal/notify"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/problems"
	"github.com/braedonsaunders/ether/internal/releasereports"
	"github.com/braedonsaunders/ether/internal/resolver"
)

// "Bad release": the owner blocks one exact release in one click (from
// Activity › Now playing, History, the play drawer or a viewer's report).
// It is blocklisted with the reason, every stream on it switches to another
// version where its app can follow, remembered picks of it are forgotten so
// the next Play searches afresh, and its cached bytes are cleared once no
// stream uses it. Viewers can only report a release (/me), never block one.

const badReleaseSource = "Blocked from Activity"

var (
	// badReleaseSwitchBudget is how long the owner's request waits for the
	// streams to switch; switches still running after it carry on.
	badReleaseSwitchBudget = 75 * time.Second
	// badReleaseClearEvery is how often a release still in use is checked
	// again before its cached bytes are cleared.
	badReleaseClearEvery = 30 * time.Second
	// badReleaseClearFor bounds how long a release is waited on.
	badReleaseClearFor = 12 * time.Hour
)

// releaseReports returns the viewer report store, or nil before the
// database is open.
func (a *App) releaseReports() *releasereports.Store {
	if a == nil || a.db == nil {
		return nil
	}
	a.releaseReportsOnce.Do(func() { a.releaseReportsStore = releasereports.New(a.db, nil) })
	return a.releaseReportsStore
}

// badReleaseHandler is mounted behind the owner API's authentication and
// CSRF guard at /api/bad-releases.
func (a *App) badReleaseHandler() http.Handler {
	mux := &route.Mux{}
	mux.HandleFunc("POST /block", a.serveBlockBadRelease)
	mux.HandleFunc("GET /reports", a.serveReleaseReports)
	mux.HandleFunc("POST /reports/dismiss", a.serveDismissReleaseReports)
	return mux
}

type badReleaseRequest struct {
	ReleaseID string `json:"releaseId"`
	Reason    string `json:"reason"`
	Note      string `json:"note"`
	// Hints from the console, used only when the server no longer knows
	// the release's title from a live stream, the play history or search.
	ReleaseName string `json:"releaseName"`
	Title       string `json:"title"`
	RatingKey   int64  `json:"ratingKey"`
}

type badReleaseResult struct {
	ReleaseID   string `json:"releaseId"`
	ReleaseName string `json:"releaseName"`
	Title       string `json:"title"`
	Reason      string `json:"reason"`
	// Streams that moved to another version, kept playing because their app
	// cannot switch mid-play, kept playing because no other version was
	// found, or were still switching when the request returned.
	Switched         int                            `json:"switched"`
	KeptCannotSwitch int                            `json:"keptCannotSwitch"`
	KeptNoAlternate  int                            `json:"keptNoAlternate"`
	Switching        int                            `json:"switching"`
	Streams          []playback.ReleaseSwitchResult `json:"streams"`
	CacheCleared     bool                           `json:"cacheCleared"`
	CacheScheduled   bool                           `json:"cacheScheduled"`
	ReportsClosed    int                            `json:"reportsClosed"`
}

func (a *App) serveBlockBadRelease(w http.ResponseWriter, r *http.Request) {
	var req badReleaseRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
	dec.DisallowUnknownFields()
	if dec.Decode(&req) != nil || strings.TrimSpace(req.ReleaseID) == "" || (req.Reason != "" && !releasereports.ValidReason(req.Reason)) {
		libJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]string{"code": "invalid", "message": "Choose a release and a reason."}})
		return
	}
	res, err := a.blockBadRelease(r.Context(), req)
	if err != nil {
		a.log.Warn("bad release: block failed", "release", req.ReleaseID, "err", err)
		libJSON(w, http.StatusInternalServerError, map[string]any{"error": map[string]string{"code": "block_failed", "message": "The release couldn't be blocked."}})
		return
	}
	libJSON(w, http.StatusOK, res)
}

// badReleaseReason is the blocklist reason: the owner's reason and note,
// then where the block came from.
func badReleaseReason(reason, note string) string {
	text := releasereports.ReasonLabel(reason)
	if note = releasereports.CleanNote(note); note != "" {
		if text == "" {
			text = note
		} else {
			text += ": " + note
		}
	}
	if text == "" {
		return badReleaseSource
	}
	return text + " · " + badReleaseSource
}

// badReleaseTarget is what Ether knows about a release being blocked.
type badReleaseTarget struct {
	release   core.Release
	titleKey  core.RatingKey
	titleName string
	playing   int // local streams on it now
}

func (a *App) badReleaseTarget(ctx context.Context, req badReleaseRequest) badReleaseTarget {
	t := badReleaseTarget{release: core.Release{ID: req.ReleaseID}}
	if a.playback != nil {
		for _, s := range a.playback.Sessions() {
			if s.Resolution == nil || s.Resolution.Release.ID != req.ReleaseID {
				continue
			}
			t.playing++
			if t.titleKey == 0 {
				t.release = s.Resolution.Release
				t.titleKey, t.titleName = s.Key, s.TitleName
			}
		}
		if t.titleKey == 0 {
			for _, s := range a.playback.RemoteSessions(ctx) {
				if s.Resolution != nil && s.Resolution.Release.ID == req.ReleaseID {
					t.release = s.Resolution.Release
					t.titleKey, t.titleName = s.Key, s.TitleName
					break
				}
			}
		}
	}
	if t.titleKey == 0 && a.stats != nil {
		if p, err := a.stats.ReleasePlay(ctx, req.ReleaseID); err == nil && p != nil {
			t.titleKey, t.titleName = core.RatingKey(p.Key), p.Title
			t.release.Name = cmp.Or(t.release.Name, p.ReleaseName)
		}
	}
	if a.resolver != nil {
		if rel, key, ok := a.resolver.LookupReleaseMeta(req.ReleaseID); ok {
			if t.release.Name == "" {
				t.release = rel
			}
			if t.titleKey == 0 {
				t.titleKey = key
			}
		}
	}
	if t.titleKey == 0 && req.RatingKey > 0 {
		t.titleKey = core.RatingKey(req.RatingKey)
	}
	t.release.Name = cmp.Or(t.release.Name, strings.TrimSpace(req.ReleaseName))
	t.titleName = cmp.Or(t.titleName, strings.TrimSpace(req.Title))
	return t
}

// blockBadRelease is the one-click "bad release" action. It never stops a
// stream: one that cannot switch keeps playing and the block applies from
// its next Play.
func (a *App) blockBadRelease(ctx context.Context, req badReleaseRequest) (badReleaseResult, error) {
	req.ReleaseID = strings.TrimSpace(req.ReleaseID)
	target := a.badReleaseTarget(ctx, req)
	reason := badReleaseReason(req.Reason, req.Note)
	out := badReleaseResult{ReleaseID: req.ReleaseID, ReleaseName: target.release.Name, Title: target.titleName, Reason: reason, Streams: []playback.ReleaseSwitchResult{}}

	// 1. Block it: the resolver never picks it again, warmed and remembered
	// sources for its title reject it, and the cache refuses new bytes.
	if a.playback != nil {
		if err := a.playback.RejectReleaseID(ctx, req.ReleaseID); err != nil {
			return out, err
		}
	}
	if a.resolver == nil {
		return out, errors.New("resolver unavailable")
	}
	if _, err := a.resolver.Block(ctx, resolver.BlockRequest{
		ReleaseID: req.ReleaseID, Name: target.release.Name, Indexer: target.release.Indexer,
		TitleKey: target.titleKey, TitleName: target.titleName,
	}, reason); err != nil {
		return out, err
	}

	// 2. Forget remembered picks of it, so the next Play searches afresh.
	// Nothing is searched or downloaded ahead of that Play.
	var title *core.Title
	if target.titleKey != 0 && a.catalog != nil {
		if t, err := a.catalog.Get(ctx, target.titleKey); err == nil {
			title = t
		}
	}
	if err := a.resolver.ForgetReleasePicks(ctx, req.ReleaseID, title); err != nil {
		a.log.Warn("bad release: forget remembered picks", "release", req.ReleaseID, "err", err)
	}
	if target.titleKey != 0 && a.playback != nil {
		a.playback.InvalidateTitleEverywhere(target.titleKey)
	}

	// 3. Switch the streams on it, through the failover path a broken
	// release takes. Switches outlive this request when they take long.
	if a.playback != nil && target.playing > 0 {
		done := make(chan []playback.ReleaseSwitchResult, 1)
		switchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Minute)
		go func() {
			defer cancel()
			done <- a.playback.SwitchOffRelease(switchCtx, req.ReleaseID, reason)
		}()
		timer := time.NewTimer(badReleaseSwitchBudget)
		select {
		case results := <-done:
			out.Streams = results
		case <-timer.C:
			out.Switching = target.playing
		}
		timer.Stop()
		for _, s := range out.Streams {
			switch s.Outcome {
			case playback.ReleaseSwitched:
				out.Switched++
			case playback.ReleaseKeptCannotSwitch:
				out.KeptCannotSwitch++
			default:
				out.KeptNoAlternate++
			}
		}
	}

	// 4. Clear its cached bytes, now or once no stream uses it.
	if a.clearBadReleaseCache(ctx, req.ReleaseID) {
		out.CacheCleared = true
	} else {
		out.CacheScheduled = a.scheduleBadReleaseClear(req.ReleaseID)
	}

	// 5. Close viewers' reports about it, and their problem.
	if store := a.releaseReports(); store != nil {
		if n, err := store.Resolve(ctx, req.ReleaseID, releasereports.StatusBlocked); err == nil {
			out.ReportsClosed = n
		}
	}
	a.resolveReportProblem(ctx, req.ReleaseID)
	a.recordBadReleaseAudit(ctx, out)
	if eng := a.problemsEngine(); eng != nil {
		sig := problems.BlockedReleaseSignal(time.Now(), out.ReleaseID, out.ReleaseName, out.Title, int64(target.titleKey), out.Reason, out.Switched, out.KeptCannotSwitch+out.KeptNoAlternate)
		eng.Record(ctx, sig)
		eng.Recovered(ctx, sig)
	}
	a.publishDashboard()
	a.notifySessionsChanged()
	return out, nil
}

// recordBadReleaseAudit adds the action's outcome to the audit log; the
// console entry for the request itself carries no details.
func (a *App) recordBadReleaseAudit(ctx context.Context, res badReleaseResult) {
	log := a.auditLog()
	if log == nil {
		return
	}
	details, _ := json.Marshal(map[string]any{
		"release": res.ReleaseName, "title": res.Title, "reason": res.Reason,
		"switched": res.Switched, "keptPlaying": res.KeptCannotSwitch + res.KeptNoAlternate,
	})
	label := "Blocked a bad release"
	if res.Title != "" {
		label += ": " + res.Title
	}
	log.Record(auditlog.Entry{
		At:       time.Now(),
		Category: auditlog.CategoryConsole,
		Action:   "release.bad",
		Label:    label,
		Actor:    "owner",
		Target:   cmp.Or(res.ReleaseName, res.ReleaseID),
		Details:  details,
	})
}

// badReleaseInUse reports whether a stream on any node still uses the
// release, or its cache still holds a live playback pin.
func (a *App) badReleaseInUse(ctx context.Context, releaseID string) bool {
	if a.playback != nil {
		for _, sessions := range [][]*core.PlaySession{a.playback.Sessions(), a.playback.RemoteSessions(ctx)} {
			for _, s := range sessions {
				if s.Resolution != nil && s.Resolution.Release.ID == releaseID {
					return true
				}
			}
		}
	}
	if a.cache != nil {
		for _, pin := range a.cache.Pins()[releaseID] {
			if pin == "playback:live" {
				return true
			}
		}
	}
	return false
}

// clearBadReleaseCache drops a blocked release's cached bytes when no
// stream uses it. It reports true once nothing of it is left to clear.
func (a *App) clearBadReleaseCache(ctx context.Context, releaseID string) bool {
	if a.cache == nil {
		return true
	}
	if a.badReleaseInUse(ctx, releaseID) {
		return false
	}
	cached := false
	for _, item := range a.cache.Releases() {
		if item.ReleaseID == releaseID {
			cached = true
			break
		}
	}
	if !cached {
		return true
	}
	// The owner and resume pins protect a release worth keeping; a blocked
	// one is not, and resume picks another version.
	for _, reason := range []string{"owner", playback.PinReasonInProgress} {
		_ = a.cache.Unpin(releaseID, reason)
	}
	return a.cache.ClearUnpinned(releaseID) == nil
}

// scheduleBadReleaseClear clears the release's bytes once no stream uses
// it. It reports false when the release is already scheduled or the app is
// closing.
func (a *App) scheduleBadReleaseClear(releaseID string) bool {
	if _, loaded := a.badReleaseClears.LoadOrStore(releaseID, struct{}{}); loaded {
		return true
	}
	started := a.background.start(func(ctx context.Context) {
		defer a.badReleaseClears.Delete(releaseID)
		deadline := time.Now().Add(badReleaseClearFor)
		ticker := time.NewTicker(badReleaseClearEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			if a.clearBadReleaseCache(ctx, releaseID) {
				a.log.Info("bad release: cleared cached bytes", "release", releaseID)
				return
			}
			if time.Now().After(deadline) {
				a.log.Warn("bad release: cached bytes still in use; leaving them to cache retention", "release", releaseID)
				return
			}
		}
	})
	if !started {
		a.badReleaseClears.Delete(releaseID)
	}
	return started
}

// ---- Viewer reports ----

type releaseReportsPage struct {
	Groups []releasereports.Group `json:"groups"`
	Open   int                    `json:"open"`
}

func (a *App) serveReleaseReports(w http.ResponseWriter, r *http.Request) {
	store := a.releaseReports()
	if store == nil {
		libJSON(w, http.StatusOK, releaseReportsPage{Groups: []releasereports.Group{}})
		return
	}
	groups, err := store.OpenGroups(r.Context())
	if err != nil {
		libJSON(w, http.StatusInternalServerError, map[string]any{"error": map[string]string{"code": "reports", "message": "Reports couldn't be read."}})
		return
	}
	libJSON(w, http.StatusOK, releaseReportsPage{Groups: groups, Open: len(groups)})
}

func (a *App) serveDismissReleaseReports(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ReleaseID string `json:"releaseId"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	store := a.releaseReports()
	if dec.Decode(&body) != nil || strings.TrimSpace(body.ReleaseID) == "" || store == nil {
		libJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]string{"code": "invalid", "message": "Choose a report."}})
		return
	}
	n, err := store.Resolve(r.Context(), strings.TrimSpace(body.ReleaseID), releasereports.StatusDismissed)
	if err != nil {
		libJSON(w, http.StatusInternalServerError, map[string]any{"error": map[string]string{"code": "reports", "message": "The report couldn't be dismissed."}})
		return
	}
	a.resolveReportProblem(r.Context(), strings.TrimSpace(body.ReleaseID))
	a.publishDashboard()
	libJSON(w, http.StatusOK, map[string]int{"dismissed": n})
}

// releaseReportsStatus is the dashboard section counting open viewer
// reports; the Problems page lists them.
func (a *App) releaseReportsStatus(ctx context.Context) any {
	store := a.releaseReports()
	if store == nil {
		return map[string]int{"open": 0}
	}
	n, err := store.OpenCount(ctx)
	if err != nil {
		return map[string]any{"open": 0, "error": "unavailable"}
	}
	return map[string]int{"open": n}
}

// releaseReporter backs "Report a problem" on /me.
type releaseReporter struct{ a *App }

type reportablePlay struct {
	PlayID      string `json:"playId"`
	Title       string `json:"title"`
	RatingKey   int64  `json:"ratingKey,omitempty"`
	Started     int64  `json:"started"`
	ReleaseName string `json:"releaseName,omitempty"`
	Reported    bool   `json:"reported"`
}

type reportablePlays struct {
	Plays      []reportablePlay `json:"plays"`
	MaxNote    int              `json:"maxNote"`
	DailyLimit int              `json:"dailyLimit"`
}

func (p releaseReporter) ReportablePlays(ctx context.Context, viewer *core.Viewer) (any, error) {
	out := reportablePlays{Plays: []reportablePlay{}, MaxNote: releasereports.MaxNote, DailyLimit: releasereports.DailyLimit}
	if viewer == nil || p.a.stats == nil {
		return out, nil
	}
	plays, err := p.a.stats.ViewerPlays(ctx, viewer.ID, releasereports.RecentPlays)
	if err != nil {
		return nil, err
	}
	reported := map[string]bool{}
	if store := p.a.releaseReports(); store != nil {
		open, err := store.OpenForViewer(ctx, viewer.ID)
		if err != nil {
			return nil, err
		}
		for _, r := range open {
			reported[r.ReleaseID] = true
		}
	}
	for _, play := range plays {
		out.Plays = append(out.Plays, reportablePlay{
			PlayID: play.ID, Title: play.Title, RatingKey: play.Key, Started: play.Started,
			ReleaseName: play.ReleaseName, Reported: reported[play.ReleaseID],
		})
	}
	return out, nil
}

func (p releaseReporter) ReportPlay(ctx context.Context, viewer *core.Viewer, playID, reason, note string) (any, error) {
	store := p.a.releaseReports()
	if viewer == nil || p.a.stats == nil || store == nil {
		return nil, core.ErrNotFound
	}
	play, err := p.a.stats.ViewerPlay(ctx, viewer.ID, playID)
	if err != nil {
		return nil, err
	}
	if play == nil {
		return nil, core.ErrNotFound
	}
	if play.ReleaseID == "" {
		return nil, releasereports.ErrInvalid
	}
	username := cmp.Or(strings.TrimSpace(viewer.Title), viewer.Username, play.Username)
	rep, err := store.Submit(ctx, releasereports.Report{
		UserID: viewer.ID, Username: username, ReleaseID: play.ReleaseID, ReleaseName: play.ReleaseName,
		RatingKey: play.Key, Title: play.Title, PlayID: play.ID, Reason: reason, Note: note,
	})
	if err != nil {
		return nil, err
	}
	ref := p.a.recordReportProblem(ctx, rep)
	p.a.notifyReleaseReport(ctx, rep, ref)
	p.a.publishReleaseReport(rep, ref)
	p.a.publishDashboard()
	return map[string]any{"reported": true, "playId": play.ID}, nil
}

// notifyReleaseReport tells the owner through their notification channels.
func (a *App) notifyReleaseReport(ctx context.Context, rep releasereports.Report, ref string) {
	if a.notifications == nil {
		return
	}
	who := cmp.Or(rep.Username, "A viewer")
	msg := who + " reported " + cmp.Or(rep.Title, "a title") + ": " + releasereports.ReasonLabel(rep.Reason) + "."
	if rep.Note != "" {
		msg += " “" + rep.Note + "”"
	}
	msg += " Review it on the Problems page."
	fields := []notify.EmbedField{{Name: "Reason", Value: releasereports.ReasonLabel(rep.Reason), Inline: true}}
	if rep.ReleaseName != "" {
		fields = append(fields, notify.EmbedField{Name: "Version", Value: rep.ReleaseName})
	}
	ev := notify.Event{Kind: "viewer.reported", Title: "Viewer reported a problem", Message: msg, Fields: fields, LinkURL: releaseReportsLink(ref)}
	if err := a.notifications.Emit(ctx, ev); err != nil {
		a.log.Warn("notify viewer report", "err", err)
	}
}

// releaseReportsLink is the absolute address of the report's problem, the
// Problems page's reports when ref is empty, or "" when the server's public
// address is unknown.
func releaseReportsLink(ref string) string {
	if ref == "" {
		if link := problemsLink(""); link != "" {
			return link + "?category=reports"
		}
		return ""
	}
	return problemsLink(ref)
}

// publishReleaseReport puts the report on the event bus, so Flows can act on
// it like any other viewer event.
func (a *App) publishReleaseReport(rep releasereports.Report, ref string) {
	key := ""
	if rep.RatingKey != 0 {
		key = core.RatingKey(rep.RatingKey).String()
	}
	a.publishEvent(events.EventViewerReleaseReported, events.ViewerReleaseReportedPayload{
		ViewerID: rep.UserID, Username: rep.Username, TitleKey: key, TitleName: rep.Title,
		ReleaseID: rep.ReleaseID, ReleaseName: rep.ReleaseName, Reason: rep.Reason, Note: rep.Note,
		LinkURL: releaseReportsLink(ref),
	}, events.WithSource("me"))
}
