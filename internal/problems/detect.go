package problems

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/logredact"
)

// Start loads mutes, records a crash left by the previous run, subscribes to
// the event bus and starts the housekeeping loop. It does no slow work on
// the caller: the crash check and first counts run in the background.
func (s *Service) Start() {
	s.mu.Lock()
	if s.started || s.db == nil {
		s.mu.Unlock()
		return
	}
	s.started = true
	ctx, cancel := context.WithCancel(context.Background())
	s.stop = cancel
	s.mu.Unlock()

	if s.opts.Bus != nil {
		s.sub = s.opts.Bus.SubscribeFunc(ctx, events.SubscriptionOptions{Name: "problems", Buffer: 1024, Patterns: eventPatterns()},
			func(ctx context.Context, ev events.Envelope) {
				if s.opts.LocalNode != "" && ev.Node != "" && ev.Node != s.opts.LocalNode {
					return
				}
				s.HandleEvent(ctx, ev)
			})
	}
	s.wg.Add(2)
	go func() {
		defer s.wg.Done()
		s.snapshotLoop(ctx)
	}()
	go func() {
		defer s.wg.Done()
		s.housekeeping(ctx)
	}()
}

// Close stops detection and removes the run marker (a clean stop).
func (s *Service) Close() {
	s.mu.Lock()
	stop, sub := s.stop, s.sub
	s.stop = nil
	s.mu.Unlock()
	if stop == nil {
		return
	}
	if sub != nil {
		sub.Unsubscribe()
		sub.Wait()
	}
	stop()
	s.wg.Wait()
	if s.opts.RunMarker != "" {
		_ = os.Remove(s.opts.RunMarker)
	}
}

func (s *Service) housekeeping(ctx context.Context) {
	s.loadMutes(ctx)
	var marker *runMarker
	var snapshots <-chan time.Time
	if s.opts.RunMarker != "" {
		marker = s.startRunMarker(ctx)
		poll := time.NewTicker(10 * time.Second)
		defer poll.Stop()
		snapshots = poll.C
	}
	s.refreshBadge(ctx)
	tick := time.NewTicker(5 * time.Minute)
	defer tick.Stop()
	lastPrune := time.Time{}
	for {
		if s.now().Sub(lastPrune) >= time.Hour {
			if err := s.prune(ctx); err != nil && ctx.Err() == nil {
				s.log.Warn("problems: prune failed", "err", err)
			}
			lastPrune = s.now()
		}
		s.resolveQuiet(ctx)
	housekeep:
		for {
			select {
			case <-ctx.Done():
				return
			case <-snapshots:
				s.saveRunMarker(marker)
			case <-tick.C:
				break housekeep
			}
		}
	}
}

func (s *Service) loadMutes(ctx context.Context) {
	rows, err := s.db.QueryContext(ctx, `SELECT type, subject_id FROM problem_mutes`)
	if err != nil {
		return
	}
	defer rows.Close()
	mutes := map[string]bool{}
	for rows.Next() {
		var typ, id string
		if rows.Scan(&typ, &id) == nil {
			mutes[key(typ, id)] = true
		}
	}
	s.mu.Lock()
	for k := range mutes {
		s.mutes[k] = true
	}
	s.mu.Unlock()
}

// resolveQuiet resolves open problems of kinds with no recovery signal once
// they have been quiet long enough. It reads only open problems.
func (s *Service) resolveQuiet(ctx context.Context) {
	now := s.now()
	rows, err := s.db.QueryContext(ctx, `SELECT id, type, last_seen FROM problems WHERE status=?`, StatusOpen)
	if err != nil {
		return
	}
	var due []string
	for rows.Next() {
		var id, typ string
		var last int64
		if rows.Scan(&id, &typ, &last) != nil {
			continue
		}
		if q := quietFor(typ); q > 0 && now.Sub(time.UnixMilli(last)) >= q {
			due = append(due, id)
		}
	}
	rows.Close()
	for _, id := range due {
		if err := s.setStatus(ctx, id, StatusResolved, "quiet", "Nothing new happened for a while, so Ether marked this fixed"); err != nil && !errors.Is(err, ErrNotFound) {
			s.log.Debug("problems: quiet resolve failed", "id", id, "err", err)
		}
	}
}

// HandleEvent turns one domain event into occurrences and recoveries.
func (s *Service) HandleEvent(ctx context.Context, ev events.Envelope) {
	if ev.Meta.DryRun {
		return
	}
	p := decode(ev)
	if rec, ok := recoveries[ev.Type]; ok {
		for _, r := range rec(p) {
			s.recover(ctx, r, ev.OccurredAt)
		}
	}
	rl, ok := rules[ev.Type]
	if !ok {
		return
	}
	o, ok := rl.build(ev, p)
	if !ok {
		return
	}
	o.At = ev.OccurredAt
	if o.Detail == nil {
		o.Detail = map[string]string{}
	}
	o.Detail["event"] = ev.Type
	if ev.Type == events.EventPlaybackSessionFailed {
		s.reportPlayFailure(ctx, p, o)
		return
	}
	if rl.threshold > 1 {
		n, ok := s.countTowards(key(o.Type, o.Subject.ID), o.At, rl.threshold, rl.window)
		if !ok {
			var existing string
			if err := s.db.QueryRowContext(ctx, `SELECT id FROM problems WHERE type=? AND subject_id=? AND status=? LIMIT 1`, o.Type, o.Subject.ID, StatusOpen).Scan(&existing); err != nil {
				return
			}
		}
		o.Count = n
	}
	s.Report(ctx, o)
}

// countTowards records one signal and reports whether the threshold is met
// (always true once the problem is open). The map is bounded.
func (s *Service) countTowards(k string, at time.Time, threshold int, window time.Duration) (int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	times := s.pending[k]
	kept := times[:0]
	for _, t := range times {
		if at.Sub(t) < window {
			kept = append(kept, t)
		}
	}
	kept = append(kept, at)
	if len(s.pending) >= maxPending {
		clear(s.pending)
	}
	if len(kept) >= threshold {
		// Once open, every further signal is an occurrence.
		s.pending[k] = kept[len(kept)-threshold+1:]
		return len(kept), true
	}
	s.pending[k] = kept
	return 0, false
}

// Report records one occurrence. It opens a problem, adds to the open one
// for the same kind and subject, or reopens one that cleared up within
// Window. Muted kinds are ignored.
func (s *Service) Report(ctx context.Context, o Occurrence) {
	if s == nil || s.db == nil || o.Type == "" {
		return
	}
	if o.At.IsZero() {
		o.At = s.now()
	}
	o.Subject.ID = clip(strings.TrimSpace(o.Subject.ID), 200)
	o.Subject.Name = clip(o.Subject.Name, 200)
	s.mu.Lock()
	muted := s.mutes[key(o.Type, o.Subject.ID)]
	s.mu.Unlock()
	if muted {
		return
	}
	s.recordMu.Lock()
	opened, reopened, r, seq, err := s.record(ctx, o)
	for try := 0; try < 3 && uniqueViolation(err) && ctx.Err() == nil; try++ {
		opened, reopened, r, seq, err = s.record(ctx, o)
	}
	s.recordMu.Unlock()
	if err != nil {
		if ctx.Err() == nil {
			s.log.Warn("problems: could not record", "type", o.Type, "err", err)
		}
		return
	}
	if r == nil {
		return // This Play already has an occurrence.
	}
	s.queueSnapshot(snapshotJob{problemID: r.ID, seq: seq, at: o.At, correlate: o.Correlate})
	s.captureMore(r, o)
	s.refreshBadge(ctx)
	s.changed()
	if opened || reopened {
		s.publish(events.EventSystemProblemOpened, r)
		if r.Severity != Info {
			s.notify(ctx, "problem.opened", r)
		}
	}
}

func (s *Service) record(ctx context.Context, o Occurrence) (opened, reopened bool, r *record, seq int64, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, false, nil, 0, err
	}
	defer tx.Rollback()
	if claimed, err := claimAttempt(ctx, tx, o); err != nil || !claimed {
		return false, false, nil, 0, err
	}
	prior := o.prior
	if prior != nil {
		claimed, err := claimAttempt(ctx, tx, *prior)
		if err != nil {
			return false, false, nil, 0, err
		}
		if !claimed {
			prior = nil
		}
	}
	r, err = s.openSubjectProblem(ctx, tx, o)
	if err != nil {
		return false, false, nil, 0, err
	}
	if r != nil {
		if subjectPriority(o.Type) > subjectPriority(r.Type) {
			r.Type, r.Severity = o.Type, specFor(o.Type).severity
			r.Facts = map[string]string{}
		} else if o.Type != r.Type {
			o.Facts = nil
		}
		o.Type = r.Type
	} else {
		r, err = s.latest(ctx, tx, o.Type, o.Subject.ID)
	}
	if err != nil {
		return false, false, nil, 0, err
	}
	sp := specFor(o.Type)
	steps := []TimelineEntry{}
	count := max(1, o.Count)
	switch {
	case r == nil:
		opened = true
		r = &record{ID: newID(), Type: o.Type, Subject: o.Subject, Severity: sp.severity, Status: StatusOpen,
			FirstSeen: o.At, LastSeen: o.At, Facts: map[string]string{}}
		r.Occurrences = count
	case r.Status != StatusOpen:
		reopened = true
		r.Status, r.ResolvedAt, r.ResolvedBy = StatusOpen, time.Time{}, ""
		r.Occurrences += 1
		r.CameBack++
		steps = append(steps, TimelineEntry{At: o.At, Kind: KindEvent, Text: "It happened again, so Ether reopened this problem"})
	default:
		r.Occurrences += 1
	}
	if o.At.After(r.LastSeen) {
		r.LastSeen = o.At
	}
	if prior != nil {
		r.Occurrences++
		if prior.At.Before(r.FirstSeen) {
			r.FirstSeen = prior.At
		}
		steps = append(steps, TimelineEntry{At: prior.At, Kind: KindOccurrence, Text: prior.Text, Detail: scrubDetail(prior.Detail)})
	}
	if o.Subject.Name != "" {
		r.Subject.Name = o.Subject.Name
	}
	for k, v := range o.Facts {
		if v != "" {
			r.Facts[k] = clip(v, 300)
		}
	}
	if raw := rawError(o.Detail); raw != "" {
		r.Facts[factRawError] = clip(logredact.String(raw), maxRawError)
	}
	if tally := o.Tally; tally > 0 {
		if opened {
			// The repeats that crossed the threshold count too.
			tally = max(tally, o.Count)
		}
		n, _ := strconv.Atoi(r.Facts[factTally])
		r.Facts[factTally] = strconv.Itoa(n + tally)
	}
	if o.GaveUp {
		n, _ := strconv.Atoi(r.Facts[factGaveUp])
		r.Facts[factGaveUp] = strconv.Itoa(n + 1)
	}
	var scopes []string
	if prior != nil {
		scopes = addPlayAffected(r, *prior, scopes)
	}
	scopes = addPlayAffected(r, o, scopes)
	for _, play := range o.interrupted {
		scopes = addPlayAffected(r, Occurrence{Title: play.Title, Viewer: play.Viewer, Device: play.Device, Play: true}, scopes)
	}
	r.Headline = clip(problemHeadline(r).english, 300)
	if opened {
		if err := s.insert(ctx, tx, r); err != nil {
			return false, false, nil, 0, err
		}
	} else if err := s.update(ctx, tx, r); err != nil {
		return false, false, nil, 0, err
	}
	for _, sc := range scopes {
		if _, err := tx.ExecContext(ctx, `INSERT INTO problem_scopes(scope,problem_id) VALUES(?,?) ON CONFLICT(scope,problem_id) DO NOTHING`, sc, r.ID); err != nil {
			return false, false, nil, 0, err
		}
	}
	for _, st := range steps {
		if _, err := s.addStep(ctx, tx, r.ID, st); err != nil {
			return false, false, nil, 0, err
		}
	}
	text := o.Text
	if o.Count > 1 && opened {
		text = fmt.Sprintf("%s (%d times in a short while)", text, o.Count)
	}
	seq, err = s.addStep(ctx, tx, r.ID, TimelineEntry{At: o.At, Kind: KindOccurrence, Text: text, Detail: scrubDetail(o.Detail)})
	if err != nil {
		return false, false, nil, 0, err
	}
	return opened, reopened, r, seq, tx.Commit()
}

func claimAttempt(ctx context.Context, tx *sql.Tx, o Occurrence) (bool, error) {
	if o.attemptID == "" {
		return true, nil
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO problem_playback_attempts(id, at) VALUES(?, ?) ON CONFLICT(id) DO NOTHING`, o.attemptID, o.At.UnixMilli())
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n != 0, err
}

func addPlayAffected(r *record, o Occurrence, scopes []string) []string {
	addRef(&r.Affected.Viewers, o.Viewer)
	addRef(&r.Affected.Devices, o.Device)
	if addTitle(&r.Affected.Titles, o.Title) {
		scopes = append(scopes, titleScope(o.Title.Key))
	}
	if release := strings.TrimSpace(o.Detail["releaseId"]); release != "" && addRelease(&r.Affected.Releases, release) {
		scopes = append(scopes, releaseScope(release))
	}
	if o.Play {
		r.Affected.Plays++
	}
	return scopes
}

// recover resolves the open problem for a recovery signal.
func (s *Service) recover(ctx context.Context, rc Recovery, at time.Time) {
	if rc.SubjectID == "" {
		return
	}
	if at.IsZero() {
		at = s.now()
	}
	s.mu.Lock()
	delete(s.pending, key(rc.Type, rc.SubjectID))
	s.mu.Unlock()
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT id FROM problems WHERE type=? AND subject_id=? AND status=? LIMIT 1`, rc.Type, rc.SubjectID, StatusOpen).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) || err != nil {
		return
	}
	if err := s.setStatusAt(ctx, id, StatusResolved, "auto", KindRecovery, rc.Text, at); err != nil {
		s.log.Debug("problems: recovery failed", "id", id, "err", err)
	}
}

// Recover resolves an open problem of typ for subjectID (direct sources
// such as the uptime heartbeat).
func (s *Service) Recover(ctx context.Context, typ, subjectID, text string) {
	if s == nil || s.db == nil {
		return
	}
	s.recover(ctx, Recovery{Type: typ, SubjectID: subjectID, Text: text}, s.now())
}

func (s *Service) setStatus(ctx context.Context, id, status, by, text string) error {
	kind := KindAction
	if by == "auto" || by == "quiet" {
		kind = KindRecovery
	}
	return s.setStatusAt(ctx, id, status, by, kind, text, s.now())
}

func (s *Service) setStatusAt(ctx context.Context, id, status, by, kind, text string, at time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	r, err := s.get(ctx, tx, id)
	if err != nil {
		return err
	}
	was := r.Status
	if was == status {
		return nil
	}
	if by == "auto" && (was != StatusOpen || at.Before(r.LastSeen)) {
		return nil
	}
	if by == "quiet" && (was != StatusOpen || at.Sub(r.LastSeen) < quietFor(r.Type)) {
		return nil
	}
	r.Status, r.ResolvedBy = status, by
	r.ResolvedAt = time.Time{}
	if status != StatusOpen {
		r.ResolvedAt = at
	}
	if status == StatusOpen {
		// A reopened problem starts its quiet clock again.
		r.LastSeen = at
	}
	if err := s.update(ctx, tx, r); err != nil {
		return err
	}
	if _, err := s.addStep(ctx, tx, r.ID, TimelineEntry{At: at, Kind: kind, Text: text}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if status != StatusOpen {
		s.endFocus(r)
	}
	s.refreshBadge(ctx)
	s.changed()
	if was == StatusOpen && status == StatusResolved {
		s.publish(events.EventSystemProblemResolved, r)
		if r.Severity != Info {
			s.notify(ctx, "problem.resolved", r)
		}
	}
	return nil
}

// Resolve marks a problem fixed by the owner.
func (s *Service) Resolve(ctx context.Context, id string) error {
	return s.setStatus(ctx, id, StatusResolved, "owner", "Marked fixed")
}

// Reopen reopens a resolved or muted problem.
func (s *Service) Reopen(ctx context.Context, id string) error {
	r, err := s.get(ctx, s.db, id)
	if err != nil {
		return err
	}
	if r.Status == StatusMuted {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM problem_mutes WHERE type=? AND subject_id=?`, r.Type, r.Subject.ID); err != nil {
			return err
		}
		s.mu.Lock()
		delete(s.mutes, key(r.Type, r.Subject.ID))
		s.mu.Unlock()
	}
	return s.setStatus(ctx, id, StatusOpen, "", "Reopened")
}

// Mute stops recording this kind of problem for this subject, and mutes
// the problem.
func (s *Service) Mute(ctx context.Context, id string) error {
	r, err := s.get(ctx, s.db, id)
	if err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO problem_mutes(type,subject_id,created_at) VALUES(?,?,?) ON CONFLICT(type,subject_id) DO NOTHING`,
		r.Type, r.Subject.ID, s.now().UnixMilli()); err != nil {
		return err
	}
	s.mu.Lock()
	s.mutes[key(r.Type, r.Subject.ID)] = true
	s.mu.Unlock()
	return s.setStatus(ctx, id, StatusMuted, "owner", "Muted: Ether won't record this kind of problem for "+r.Subject.Name+" again")
}

// RunAction starts a fix and notes it on the timeline.
func (s *Service) RunAction(ctx context.Context, id, action string) error {
	r, err := s.get(ctx, s.db, id)
	if err != nil {
		return err
	}
	a, ok := s.opts.Actions[action]
	label, named := actionLabels[action]
	if !ok || !named || specFor(r.Type).action != action {
		return errUnknownAction
	}
	if err := a.Run(ctx, r.Subject.ID); err != nil {
		return err
	}
	if _, err := s.addStep(ctx, s.db, r.ID, TimelineEntry{At: s.now(), Kind: KindAction, Text: label.other + " (started from this page)"}); err != nil {
		return err
	}
	s.changed()
	return nil
}

var errUnknownAction = errors.New("unknown action")

// captureMore turns on extra detail for this subject on the second
// occurrence, until the next occurrence or FocusFor.
func (s *Service) captureMore(r *record, o Occurrence) {
	if len(o.Scopes) == 0 && len(s.focusOf(r.ID).scopes) == 0 {
		return
	}
	s.mu.Lock()
	prev, had := s.focus[r.ID]
	if had {
		delete(s.focus, r.ID)
	}
	s.mu.Unlock()
	if had {
		for _, sc := range prev.scopes {
			debuggate.Unfocus(sc)
		}
		return
	}
	if r.Occurrences != 2 {
		return
	}
	until := s.now().Add(FocusFor)
	var scopes []string
	for _, sc := range o.Scopes {
		if sc == "" || strings.HasSuffix(sc, ":") {
			continue
		}
		debuggate.Focus(sc, until)
		scopes = append(scopes, sc)
	}
	if len(scopes) == 0 {
		return
	}
	s.mu.Lock()
	if len(s.focus) >= debuggate.MaxFocus {
		for id, f := range s.focus {
			if f.until.Before(s.now()) {
				delete(s.focus, id)
			}
		}
	}
	s.focus[r.ID] = focusState{scopes: scopes, until: until}
	s.mu.Unlock()
}

func (s *Service) focusOf(id string) focusState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.focus[id]
}

func (s *Service) endFocus(r *record) {
	s.mu.Lock()
	f, ok := s.focus[r.ID]
	delete(s.focus, r.ID)
	s.mu.Unlock()
	if ok {
		for _, sc := range f.scopes {
			debuggate.Unfocus(sc)
		}
	}
}

func (s *Service) changed() {
	if s.opts.Changed != nil {
		s.opts.Changed()
	}
}

// publish raises system.problem.opened or system.problem.resolved for flows
// and the audit log.
func (s *Service) publish(typ string, r *record) {
	if s.opts.Bus == nil {
		return
	}
	if err := s.opts.Bus.PublishTyped(typ, events.SystemProblemPayload{
		ProblemID: r.ID, Kind: r.Type, Severity: r.Severity, Headline: r.Headline,
		SubjectKind: r.Subject.Kind, SubjectID: r.Subject.ID, SubjectName: r.Subject.Name, Occurrences: r.Occurrences,
	}, events.WithSource("problems")); err != nil {
		s.log.Debug("problems: event not published", "err", err)
	}
}

func (s *Service) notify(ctx context.Context, kind string, r *record) {
	if s.opts.Notify == nil {
		return
	}
	link := "/problems/open"
	title := "Problem: " + r.Headline
	message := problemSummary(r).english
	if kind == "problem.resolved" {
		link = "/problems/resolved"
		title = "Fixed: " + r.Headline
		message = "This problem cleared up."
	}
	s.opts.Notify(ctx, kind, title, message, link)
}

// badgeTTL bounds how stale the cached counts may be (other cluster nodes
// record problems too).
const badgeTTL = 15 * time.Second

// Summary returns the open counts, cached for badgeTTL.
func (s *Service) Summary(ctx context.Context) Badge {
	if s == nil {
		return Badge{}
	}
	if s.db != nil && s.now().UnixMilli()-s.badgeAt.Load() > badgeTTL.Milliseconds() {
		s.refreshBadge(ctx)
	}
	return *s.badge.Load()
}

// Get returns one problem with its timeline.
func (s *Service) Get(ctx context.Context, id string) (*Problem, error) {
	r, err := s.get(ctx, s.db, id)
	if err != nil {
		return nil, err
	}
	tl, err := s.timeline(ctx, id)
	if err != nil {
		return nil, err
	}
	related, err := s.related(ctx, id)
	if err != nil {
		return nil, err
	}
	sp := displayedSpec(r)
	summary := problemSummary(r)
	p := &Problem{
		Summary: r.summary(), SummaryText: summary.english, SummaryKey: summary.key, SummaryParams: summary.params,
		AlreadyDone: alreadyDoneFor(sp), Fixes: s.fixesFor(r), Timeline: tl, Error: r.Facts[factRawError], Related: related,
		AffectedDetail: AffectedDetail{Viewers: nonNil(r.Affected.Viewers), Devices: nonNil(r.Affected.Devices), Titles: nonNil(r.Affected.Titles)},
	}
	if f := s.focusOf(id); len(f.scopes) > 0 && f.until.After(s.now()) {
		p.AlreadyDone = append(p.AlreadyDone, doneExtraLogging.with().line())
	}
	return p, nil
}

func nonNil[T any](v []T) []T {
	if v == nil {
		return []T{}
	}
	return v
}

func addRef(list *[]Ref, r *Ref) {
	if r == nil || r.ID == "" {
		return
	}
	for i, have := range *list {
		if have.ID == r.ID {
			if r.Name != "" {
				(*list)[i].Name = r.Name
			}
			return
		}
	}
	if len(*list) < maxRefs {
		*list = append(*list, Ref{ID: clip(r.ID, 200), Name: clip(r.Name, 200)})
	}
}

// addTitle adds t and reports whether it was new and kept.
func addTitle(list *[]TitleRef, t *TitleRef) bool {
	if t == nil || t.Key == "" {
		return false
	}
	for _, have := range *list {
		if have.Key == t.Key {
			return false
		}
	}
	if len(*list) < maxRefs {
		*list = append(*list, TitleRef{Key: clip(t.Key, 200), Title: clip(t.Title, 200)})
		return true
	}
	return false
}

// addRelease adds a release id and reports whether it was new and kept.
func addRelease(list *[]string, id string) bool {
	id = clip(id, 200)
	if slices.Contains(*list, id) || len(*list) >= maxRefs {
		return false
	}
	*list = append(*list, id)
	return true
}

func titleScope(key string) string  { return "title:" + clip(key, 200) }
func releaseScope(id string) string { return "release:" + clip(id, 200) }

// Facts kept for the drawer and summaries.
const (
	factRawError = "rawError"
	factTally    = "tally"
	factGaveUp   = "gaveUp"
	maxRawError  = 1000
)

// rawError is the technical error an occurrence carries, if any.
func rawError(d map[string]string) string {
	for _, k := range []string{"error", "lastError", "reason"} {
		if v := strings.TrimSpace(d[k]); v != "" {
			return v
		}
	}
	return ""
}
