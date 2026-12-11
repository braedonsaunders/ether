package problems

import (
	"context"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Options configure an Engine.
type Options struct {
	Store  *Store
	Logger *slog.Logger
	Now    func() time.Time
	// Logs supplies recent server log lines for timelines; nil keeps none.
	Logs *LogTap
	// OnOpened runs, off the caller's path, for a situation that opened or
	// came back, unless it is muted or only informational.
	OnOpened func(s Situation, reopened bool)
	// OnChange runs after the open counts change.
	OnChange func()
	// FlushEvery bounds how long a signal waits before it is written.
	FlushEvery time.Duration
	// QueueSize bounds signals waiting to be written; more are dropped.
	QueueSize int
}

// Brief is an open situation as the dashboard lists it.
type Brief struct {
	Ref      string    `json:"ref"`
	Title    string    `json:"title"`
	Category string    `json:"category"`
	Cause    string    `json:"cause"`
	Subject  string    `json:"subject,omitempty"`
	Severity string    `json:"severity"`
	Count    int       `json:"count"`
	LastSeen time.Time `json:"lastSeen"`
}

// Summary is the dashboard section behind the Problems badge, the Overview
// card and the Health row.
type Summary struct {
	Counts
	Recent []Brief `json:"recent"`
	// Dropped counts signals shed because the queue was full.
	Dropped uint64 `json:"dropped,omitempty"`
}

type cached struct {
	id       int64
	status   string
	category string
	cause    string
	subject  string
	lastSeen time.Time
}

// Engine folds signals into situations. Observe never blocks; Ref writes at
// once, for a player that needs the situation's reference now.
type Engine struct {
	opts    Options
	queue   chan Signal
	dropped atomic.Uint64

	mu      sync.Mutex
	cache   map[string]cached
	summary Summary
	started bool
	closed  bool
	stop    chan struct{}
	done    chan struct{}
}

// refTimeout bounds the write a player's error waits for.
const refTimeout = 2 * time.Second

// NewEngine returns an engine; call Start to begin writing.
func NewEngine(opts Options) *Engine {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.FlushEvery <= 0 {
		opts.FlushEvery = 2 * time.Second
	}
	if opts.QueueSize <= 0 {
		opts.QueueSize = 1024
	}
	return &Engine{
		opts: opts, queue: make(chan Signal, opts.QueueSize), cache: map[string]cached{},
		summary: Summary{Recent: []Brief{}}, stop: make(chan struct{}), done: make(chan struct{}),
	}
}

// Start loads the open situations and runs the writer.
func (e *Engine) Start() {
	if e == nil {
		return
	}
	e.mu.Lock()
	if e.started || e.closed {
		e.mu.Unlock()
		return
	}
	e.started = true
	e.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	e.refresh(ctx)
	cancel()
	go e.run()
}

// Close writes what is queued and stops the writer.
func (e *Engine) Close() {
	if e == nil {
		return
	}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return
	}
	e.closed = true
	started := e.started
	e.mu.Unlock()
	close(e.stop)
	if started {
		<-e.done
	}
}

// Store returns the engine's store.
func (e *Engine) Store() *Store {
	if e == nil {
		return nil
	}
	return e.opts.Store
}

// Observe queues a signal. It never blocks: a full queue drops it.
func (e *Engine) Observe(sig Signal) {
	if e == nil || !validCategory(sig.Category) || sig.Cause == "" {
		return
	}
	if sig.At.IsZero() {
		sig.At = e.opts.Now().UTC()
	}
	select {
	case e.queue <- sig:
	default:
		e.dropped.Add(1)
	}
}

// Ref returns the reference of the situation sig belongs to, creating or
// reopening it when needed. It is for a player about to show a generic
// error, so it waits at most refTimeout and returns "" when it cannot tell.
func (e *Engine) Ref(ctx context.Context, sig Signal) string {
	if e == nil || !validCategory(sig.Category) || sig.Cause == "" {
		return ""
	}
	if sig.At.IsZero() {
		sig.At = e.opts.Now().UTC()
	}
	sig = e.resolveSubject(sig)
	key := sig.Key()
	e.mu.Lock()
	c, ok := e.cache[key]
	e.mu.Unlock()
	if ok && c.status != StatusResolved {
		return RefOf(c.id)
	}
	return e.write(ctx, sig)
}

// Record writes sig at once and returns its situation's reference, or ""
// when it could not. It is for a caller that links to the situation, like
// a viewer's report.
func (e *Engine) Record(ctx context.Context, sig Signal) string {
	if e == nil || !validCategory(sig.Category) || sig.Cause == "" {
		return ""
	}
	if sig.At.IsZero() {
		sig.At = e.opts.Now().UTC()
	}
	return e.write(ctx, e.resolveSubject(sig))
}

func (e *Engine) write(ctx context.Context, sig Signal) string {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), refTimeout)
	defer cancel()
	changes, err := e.opts.Store.apply(ctx, []batch{{key: sig.Key(), signals: []Signal{e.withLogs(sig)}}})
	if err != nil || len(changes) == 0 {
		if err != nil {
			e.opts.Logger.Warn("problems: could not record a problem", "component", "problems", "err", err)
		}
		return ""
	}
	e.applied(changes)
	return changes[0].situation.Ref
}

// resolveSubject gives a signal that cannot name its subject the subject
// of the most recent open situation of the same cause.
func (e *Engine) resolveSubject(sig Signal) Signal {
	if sig.Subject != "" || !sharedCauses[sig.Cause] {
		return sig
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	var best cached
	for _, c := range e.cache {
		if c.status == StatusResolved || c.category != sig.Category || c.cause != sig.Cause || c.subject == "" {
			continue
		}
		if best.id == 0 || c.lastSeen.After(best.lastSeen) {
			best = c
		}
	}
	if best.id != 0 {
		sig.Subject = best.subject
		if sig.Details.Source == "" && sig.Category == CategorySources {
			sig.Details.Source = best.subject
		}
	}
	return sig
}

// withLogs adds recent server log lines that mention the signal's terms.
func (e *Engine) withLogs(sig Signal) Signal {
	if e.opts.Logs == nil || len(sig.Details.Logs) > 0 {
		return sig
	}
	sig.Details.Logs = e.opts.Logs.Related(sig.Terms, sig.At, 2*time.Minute, maxLogLines)
	return sig
}

// SetStatus resolves, mutes or reopens a situation.
func (e *Engine) SetStatus(ctx context.Context, id int64, status string) (Situation, error) {
	sit, err := e.opts.Store.SetStatus(ctx, id, status)
	if err != nil {
		return sit, err
	}
	e.mu.Lock()
	e.cache[sit.Key] = cachedOf(sit)
	e.mu.Unlock()
	e.refreshSummary(ctx)
	return sit, nil
}

// Recovered resolves the situation sig names, when a cause cleared by
// itself (an indexer back up, a backup that succeeded).
func (e *Engine) Recovered(ctx context.Context, sig Signal) {
	if e == nil {
		return
	}
	sit, changed, err := e.opts.Store.ResolveKey(ctx, sig.Key())
	if err != nil || !changed {
		return
	}
	e.mu.Lock()
	e.cache[sit.Key] = cachedOf(sit)
	e.mu.Unlock()
	e.refreshSummary(ctx)
}

// Summary returns the latest counts and open situations.
func (e *Engine) Summary() Summary {
	if e == nil {
		return Summary{Recent: []Brief{}}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	out := e.summary
	out.Dropped = e.dropped.Load()
	return out
}

func cachedOf(s Situation) cached {
	return cached{id: s.ID, status: s.Status, category: s.Category, cause: s.Cause, subject: s.Subject, lastSeen: s.LastSeen}
}

func (e *Engine) run() {
	defer close(e.done)
	flush := time.NewTicker(e.opts.FlushEvery)
	defer flush.Stop()
	refresh := time.NewTicker(30 * time.Second)
	defer refresh.Stop()
	prune := time.NewTicker(time.Hour)
	defer prune.Stop()
	pending := map[string]*batch{}
	var order []string
	queued := 0
	plays := recentPlays{}
	generation := 0
	write := func() {
		if queued == 0 {
			return
		}
		batches := make([]batch, 0, len(order))
		for _, key := range order {
			batches = append(batches, *pending[key])
		}
		pending, order, queued = map[string]*batch{}, nil, 0
		generation++
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		changes, err := e.opts.Store.apply(ctx, batches)
		if err != nil {
			e.opts.Logger.Warn("problems: write failed", "component", "problems", "situations", len(batches), "err", err)
			return
		}
		e.applied(changes)
	}
	add := func(sig Signal) {
		sig = e.withLogs(e.resolveSubject(sig))
		key := sig.Key()
		id := playIdentity(sig)
		if seen, ok := plays.seen(id, sig); ok {
			// The second report of one failed play: fold it into the first
			// while that is still pending, else it is already counted.
			plays.folded(id)
			if seen.generation == generation {
				if b := pending[seen.key]; b != nil && seen.index < len(b.signals) {
					mergePlay(&b.signals[seen.index], sig)
				}
			}
			return
		}
		b := pending[key]
		if b == nil {
			b = &batch{key: key}
			pending[key] = b
			order = append(order, key)
		}
		b.signals = append(b.signals, sig)
		plays.remember(id, recentPlay{at: sig.At, key: key, index: len(b.signals) - 1, generation: generation, sessionID: sig.Details.SessionID})
		queued++
	}
	for {
		select {
		case <-e.stop:
			for {
				select {
				case sig := <-e.queue:
					add(sig)
					continue
				default:
				}
				break
			}
			write()
			return
		case sig := <-e.queue:
			add(sig)
			if queued >= 256 {
				write()
			}
		case <-flush.C:
			write()
		case <-refresh.C:
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			e.refresh(ctx)
			cancel()
		case <-prune.C:
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			if err := e.opts.Store.Prune(ctx); err != nil {
				e.opts.Logger.Warn("problems: retention failed", "component", "problems", "err", err)
			}
			cancel()
		}
	}
}

// playFoldWindow is how close the two reports of one failed play arrive:
// the request path reports the attempt and the session its own failure.
const playFoldWindow = 10 * time.Second

// maxRecentPlays bounds the plays remembered for folding.
const maxRecentPlays = 1024

type recentPlay struct {
	at         time.Time
	key        string
	index      int
	generation int
	sessionID  string
	// fold is spent: one play is reported at most twice.
	spent bool
}

// recentPlays remembers the last failed play by viewer and title, so a
// play reported twice counts once. Reports with different session ids are
// different plays, and a report folds into another at most once, so a
// quick retry still counts (and reopens a resolved situation).
type recentPlays map[string]recentPlay

// playIdentity names the play a signal reports, or "" when it reports no
// viewer's play.
func playIdentity(sig Signal) string {
	if sig.ViewerID == 0 || sig.Details.Stage == "" || sig.Cause == CauseViewerReported {
		return ""
	}
	if sig.RatingKey == 0 && sig.TitleName == "" {
		return ""
	}
	return strconv.FormatInt(sig.ViewerID, 10) + "/" + strconv.FormatInt(sig.RatingKey, 10) + "/" + sig.TitleName
}

func (r recentPlays) seen(id string, sig Signal) (recentPlay, bool) {
	if id == "" {
		return recentPlay{}, false
	}
	p, ok := r[id]
	if !ok || p.spent {
		return recentPlay{}, false
	}
	if p.sessionID != "" && sig.Details.SessionID != "" && p.sessionID != sig.Details.SessionID {
		return recentPlay{}, false
	}
	gap := sig.At.Sub(p.at)
	if gap < 0 {
		gap = -gap
	}
	return p, gap < playFoldWindow
}

// folded spends id's fold.
func (r recentPlays) folded(id string) {
	if p, ok := r[id]; ok {
		p.spent = true
		r[id] = p
	}
}

func (r recentPlays) remember(id string, p recentPlay) {
	if id == "" {
		return
	}
	if len(r) >= maxRecentPlays {
		for k, old := range r {
			if p.at.Sub(old.at) >= playFoldWindow {
				delete(r, k)
			}
		}
	}
	if len(r) < maxRecentPlays {
		r[id] = p
	}
}

// mergePlay folds a second report of one play into the first: it keeps a
// session id and, when either report says the play never started, says so.
func mergePlay(into *Signal, other Signal) {
	if into.Details.SessionID == "" {
		into.Details.SessionID = other.Details.SessionID
	}
	if sessionStage(into.Details.Stage) && !sessionStage(other.Details.Stage) {
		into.Summary, into.Details.Stage = other.Summary, other.Details.Stage
		if strings.HasSuffix(into.Title, " stopped while playing") && strings.HasSuffix(other.Title, " failed to start") {
			into.Title = other.Title
		}
	}
	if into.Error == "" {
		into.Error = other.Error
	}
	into.Terms = append(into.Terms, other.Terms...)
}

// sessionStage reports a failure after the session existed.
func sessionStage(stage string) bool {
	return stage == "delivery" || stage == "playback"
}

// applied updates the cache and announces new situations.
func (e *Engine) applied(changes []change) {
	e.mu.Lock()
	for _, c := range changes {
		e.cache[c.situation.Key] = cachedOf(c.situation)
	}
	e.mu.Unlock()
	for _, c := range changes {
		s := c.situation
		if (c.opened || c.reopened) && s.Status == StatusOpen && SeverityRank(s.Severity) >= SeverityRank(SeverityWarning) && e.opts.OnOpened != nil {
			e.opts.OnOpened(s, c.reopened)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	e.refreshSummary(ctx)
}

// refresh reloads the open and muted situations, so situations other
// nodes opened or resolved are known here too.
func (e *Engine) refresh(ctx context.Context) {
	if e.opts.Store == nil {
		return
	}
	open, err := e.opts.Store.List(ctx, Query{Status: StatusOpen, Limit: 500})
	if err != nil {
		e.opts.Logger.Warn("problems: could not load open situations", "component", "problems", "err", err)
		return
	}
	muted, err := e.opts.Store.List(ctx, Query{Status: StatusMuted, Limit: 500})
	if err != nil {
		return
	}
	next := make(map[string]cached, len(open)+len(muted))
	for _, s := range append(open, muted...) {
		next[s.Key] = cachedOf(s)
	}
	e.mu.Lock()
	e.cache = next
	e.mu.Unlock()
	e.refreshSummary(ctx)
}

func (e *Engine) refreshSummary(ctx context.Context) {
	if e.opts.Store == nil {
		return
	}
	counts, err := e.opts.Store.Counts(ctx)
	if err != nil {
		return
	}
	open, err := e.opts.Store.List(ctx, Query{Status: StatusOpen, Limit: 3})
	if err != nil {
		return
	}
	recent := make([]Brief, 0, len(open))
	for _, s := range open {
		recent = append(recent, Brief{Ref: s.Ref, Title: s.Title, Category: s.Category, Cause: s.Cause, Subject: s.Subject, Severity: s.Severity, Count: s.Count, LastSeen: s.LastSeen})
	}
	e.mu.Lock()
	changed := e.summary.Counts != counts || !sameBriefs(e.summary.Recent, recent)
	e.summary = Summary{Counts: counts, Recent: recent}
	e.mu.Unlock()
	if changed && e.opts.OnChange != nil {
		e.opts.OnChange()
	}
}

func sameBriefs(a, b []Brief) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Ref != b[i].Ref || a[i].Count != b[i].Count || a[i].Severity != b[i].Severity || !strings.EqualFold(a[i].Title, b[i].Title) {
			return false
		}
	}
	return true
}
