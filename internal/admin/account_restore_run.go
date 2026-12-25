package admin

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/auditlog"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/store"
)

// DebridAccounts serves the owner's care of debrid accounts: backups, and
// the one restore that may run on this server. Both belong to this server:
// the files to its data directory, the restore to its memory.
//
// It alone offers plans and takes them. While a restore runs, the run has
// its plan to itself and no other is offered; what it leaves is offered
// again, with a new token, when it ends.
//
// mu is held for what is in memory only. File work, the audit log and the
// provider come outside it, so that Status and Stop always answer.
type DebridAccounts struct {
	backups  *AccountBackups
	accounts accountChecks
	// start runs work that outlives a request, until the server stops.
	start func(func(context.Context)) bool
	audit accountAudit
	log   *slog.Logger
	// pause waits for d, or ends early with the context's error.
	pause func(ctx context.Context, d time.Duration) error

	// note is held to write or dismiss the note of a restore, and never by
	// who holds mu.
	note sync.Mutex

	mu   sync.Mutex
	last *restoreRun // the one that runs, or ran last
}

// accountAudit is the audit log (auditlog.Store).
type accountAudit interface {
	Add(context.Context, auditlog.Entry) error
	Record(auditlog.Entry)
}

// accountChecks is what a page can be told before it asks for anything
// (debrid.Service).
type accountChecks interface {
	Accounts() []debrid.AccountRef
	CanList(providerID string) error
	RestoreReady(providerID string) error
	RestoreNeedsAgreement(providerID string) bool
}

// NewDebridAccounts returns the care of s's accounts. start must cancel the
// work's context when the server stops, and wait for the work.
func NewDebridAccounts(dataDir string, s *debrid.Service, start func(func(context.Context)) bool, audit *auditlog.Store, log *slog.Logger) *DebridAccounts {
	return &DebridAccounts{backups: NewAccountBackups(dataDir, s), accounts: s, start: start, audit: audit, log: log, pause: pauseFor}
}

func pauseFor(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// accountName is the name of an account in use, "" of any other.
func (d *DebridAccounts) accountName(id string) string {
	for _, a := range d.accounts.Accounts() {
		if a.ID == id {
			return shortAccountName(a.Name)
		}
	}
	return ""
}

// shortAccountName keeps a name from filling an entry of the audit log.
func shortAccountName(name string) string {
	if len(name) > maxAccountName {
		name = strings.ToValidUTF8(name[:maxAccountName], "")
	}
	return name
}

type restoreState string

const (
	restoreNone     restoreState = "none"     // since the server started
	restoreRunning  restoreState = "running"  // it adds, or is about to
	restoreWaiting  restoreState = "waiting"  // until goesOn, then it runs again
	restoreStopping restoreState = "stopping" // the owner stopped it; its last request ends
	restoreFinished restoreState = "finished" // every chosen row is decided
	restoreStopped  restoreState = "stopped"  // by the owner, with rows left
	restoreFailed   restoreState = "failed"   // by err
	// restoreInterrupted: the server ended while it ran. Nothing goes on.
	restoreInterrupted restoreState = "interrupted"
)

// restoreStatus is what is known of a restore.
type restoreStatus struct {
	state             restoreState
	provider, account string // the account's id and its name
	started, ended    time.Time
	goesOn            time.Time
	chosen            int
	// counted: what follows is known. After a restart it is not.
	counted         bool
	sent, remaining int
	outcomes        map[string]int // of the chosen rows
	mayDownload     bool           // the agreement in force
	token           string         // to go on with, while it is good
	expires         time.Time
	err             error
	unrecorded      *restoreRow // the row whose change could not be recorded
}

// restoreRow is a row of the plan with its index.
type restoreRow struct {
	index int
	AccountRestoreRow
}

// restoreRun is one restore, through all its waits. DebridAccounts.mu
// guards it.
type restoreRun struct {
	restoreStatus
	rows   []AccountRestoreRow // the whole plan
	chosen []int               // of rows, in their order
	cancel context.CancelFunc
	logged map[int]string // what the audit log says of a row
}

func newRestoreRun(p *restorePreview, account string, now time.Time) *restoreRun {
	r := &restoreRun{rows: slices.Clone(p.plan.Rows), logged: map[int]string{}}
	r.restoreStatus = restoreStatus{state: restoreRunning, provider: p.plan.ProviderID, account: account, started: now,
		counted: true, sent: p.sent, remaining: len(p.open), outcomes: map[string]int{}, mayDownload: p.mayDownload}
	for i, row := range r.rows {
		if row.Outcome == "" {
			continue
		}
		r.chosen = append(r.chosen, i)
		r.outcomes[row.Outcome]++
		if row.Outcome != string(debrid.RestoreSkipped) {
			r.logged[i] = row.Outcome
		}
	}
	r.restoreStatus.chosen = len(r.chosen)
	return r
}

func (r *restoreRun) active() bool {
	return r != nil && (r.state == restoreRunning || r.state == restoreWaiting || r.state == restoreStopping)
}

const (
	// restoreIdleRuns ends a restore that ran this often in a row, about four
	// hours, without sending or deciding anything: a row can stay open for
	// good.
	restoreIdleRuns = 60
	// restoreIdleWait is the longest wait added to the one a run asked for.
	restoreIdleWait = 4 * time.Minute
)

var (
	errRestoreRunning  = errors.New("a restore is running on this server")
	errRestoreIdle     = errors.New("nothing about the rows that are left has changed for hours")
	errRestoreCrashed  = errors.New("the restore ended unexpectedly")
	errServerStopping  = errors.New("the server is stopping")
	errRestoreUnmarked = errors.New("the restore could not be noted in the data directory")
	// errRestoreUnrecorded stays without the write's error, which could read
	// as one that passes.
	errRestoreUnrecorded = errors.New("a change to the account could not be recorded")
)

// Plan says what putting the backup back would do, and until when the token
// is good. Without a token noRestore says why, or there is nothing to choose.
func (d *DebridAccounts) Plan(ctx context.Context, backup, provider string) (plan AccountRestorePlan, expires time.Time, noRestore, err error) {
	last, running := d.latest()
	if running {
		return plan, expires, nil, errRestoreRunning // before the account is read
	}
	p, err := d.backups.preview(ctx, backup, provider)
	if err != nil {
		return plan, expires, nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.last.active() {
		return plan, expires, nil, errRestoreRunning
	}
	if d.last != last {
		// A whole restore ran meanwhile. What it left stays on offer.
		return plan, expires, nil, errRestorePlan
	}
	noRestore = d.accounts.RestoreReady(provider)
	if plan, err = d.backups.offer(p, noRestore == nil); err != nil {
		return plan, expires, nil, err
	}
	expires, _ = d.backups.expires(plan.Token)
	return plan, expires, noRestore, nil
}

// Start begins a restore of the chosen rows, or goes on with one that ended
// with rows left, and returns once it is noted: the token is spent. What can
// be refused without asking the provider is refused here, and the token stays
// good.
func (d *DebridAccounts) Start(ctx context.Context, token string, choice AccountRestoreChoice) (status restoreStatus, err error) {
	access, _ := RequestAccess(ctx)
	r, p, undo, err := d.reserve(ctx, token, choice)
	if err != nil {
		return restoreStatus{}, err
	}
	// The worker has its answer whatever happens here: the restore, or nil.
	accepted := make(chan func(context.Context), 1)
	begun, left := false, false // left: the worker is gone; d.mu guards it
	defer func() {
		if !begun {
			undo()
			accepted <- nil
		}
	}()
	if !d.start(func(ctx context.Context) {
		select {
		case run := <-accepted:
			if run != nil {
				run(ctx)
			}
			return
		case <-ctx.Done():
		}
		// The server stops. It does not wait for the note.
		d.mu.Lock()
		left = true
		d.mu.Unlock()
		select {
		case run := <-accepted: // before left was set
			if run != nil {
				run(ctx)
			}
		default:
		}
	}) {
		return restoreStatus{}, errServerStopping
	}
	if err := d.mark(r); err != nil {
		return restoreStatus{}, err
	}
	d.mu.Lock()
	if begun = !left; begun {
		status = d.status()
		accepted <- func(ctx context.Context) { d.run(ctx, access, r, p) }
	}
	d.mu.Unlock()
	if !begun {
		d.unmark() // nothing was sent
		return restoreStatus{}, errServerStopping
	}
	return status, nil
}

// reserve makes the restore the one that runs, with the plan as its own. undo
// takes that back when it did not begin.
func (d *DebridAccounts) reserve(ctx context.Context, token string, choice AccountRestoreChoice) (r *restoreRun, p restorePreview, undo func(), err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.last.active() {
		return nil, p, nil, errRestoreRunning
	}
	p, putBack, err := d.backups.take(ctx, token, choice, func(p *restorePreview) error {
		provider := p.plan.ProviderID
		if err := d.accounts.RestoreReady(provider); err != nil {
			return err
		}
		if !p.mayDownload && d.accounts.RestoreNeedsAgreement(provider) {
			return debrid.ErrRestoreDownloads
		}
		r = newRestoreRun(p, d.accountName(provider), d.backups.now())
		return nil
	})
	if err != nil {
		return nil, p, nil, err
	}
	before := d.last
	d.last = r
	return r, p, func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		d.last = before
		putBack()
	}, nil
}

// Stop ends the restore that runs, or the note of one the server's end
// interrupted. What was put back stays.
func (d *DebridAccounts) Stop() restoreStatus {
	d.mu.Lock()
	none := d.last == nil
	if d.last.active() {
		d.last.state = restoreStopping
		if d.last.cancel != nil {
			d.last.cancel()
		}
	}
	d.mu.Unlock()
	if none {
		d.dismiss()
	}
	return d.Status()
}

// dismiss removes the note an earlier start of the server left. While
// somebody else is at the note there is nothing to dismiss: a restore begins.
func (d *DebridAccounts) dismiss() {
	if !d.note.TryLock() {
		return
	}
	defer d.note.Unlock()
	if last, _ := d.latest(); last == nil {
		d.unmark()
	}
}

// latest is the restore that runs or ran last, and whether it runs.
func (d *DebridAccounts) latest() (*restoreRun, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.last, d.last.active()
}

// Status is what is known of the restore that runs or ran last.
func (d *DebridAccounts) Status() restoreStatus {
	noted := restoreStatus{state: restoreNone}
	if last, _ := d.latest(); last == nil {
		noted = d.marked()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.last == nil {
		return noted
	}
	return d.status()
}

// status is what is known of the last restore, with d.mu held.
func (d *DebridAccounts) status() restoreStatus {
	out := d.last.restoreStatus
	out.outcomes = maps.Clone(out.outcomes)
	if out.token != "" {
		var good bool
		if out.expires, good = d.backups.expires(out.token); !good {
			out.token = ""
		}
	}
	return out
}

// Rows are up to limit chosen rows after index after, and whether more
// follow.
func (d *DebridAccounts) Rows(after, limit int) (rows []restoreRow, more bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.last == nil {
		return nil, false
	}
	from, found := slices.BinarySearch(d.last.chosen, after)
	if found {
		from++
	}
	left := d.last.chosen[from:]
	for _, i := range left[:min(limit, len(left))] {
		rows = append(rows, restoreRow{i, d.last.rows[i]})
	}
	return rows, len(left) > len(rows)
}

// run works through the restore and all its waits. p is its own.
func (d *DebridAccounts) run(ctx context.Context, access Access, r *restoreRun, p restorePreview) {
	server := ctx
	// The restore is the owner's who asked for it; that request is over.
	ctx, cancel := context.WithCancel(context.WithValue(ctx, accessKey{}, access))
	defer cancel()
	err := errRestoreCrashed // unless passes returns
	defer func() { d.end(r, p, server.Err() != nil, err) }()
	d.mu.Lock()
	r.cancel = cancel
	if r.state == restoreStopping {
		cancel()
	}
	d.mu.Unlock()
	err = d.passes(ctx, r, &p, func(step restoreStep) error { return d.asked(ctx, access, r, step) })
}

// passes works on p, and again after each wait, until every row is decided
// or something lasting stops it.
func (d *DebridAccounts) passes(ctx context.Context, r *restoreRun, p *restorePreview, each func(restoreStep) error) error {
	for idle, sent, left := 0, -1, -1; ; {
		if err := ctx.Err(); err != nil {
			return err
		}
		goesOn, err := d.backups.work(ctx, p, each)
		if err != nil || len(p.open) == 0 {
			return err
		}
		if idle++; p.sent != sent || len(p.open) != left {
			idle, sent, left = 0, p.sent, len(p.open)
		}
		if idle >= restoreIdleRuns {
			return errRestoreIdle
		}
		if idle > 0 {
			goesOn = goesOn.Add(min(debrid.RestoreRetry<<min(idle-1, 8), restoreIdleWait))
		}
		d.wait(r, restoreRunning, restoreWaiting, goesOn)
		if err := d.pause(ctx, goesOn.Sub(d.backups.now())); err != nil {
			return err
		}
		d.wait(r, restoreWaiting, restoreRunning, time.Time{})
	}
}

// wait moves a run from one state to the other, unless it was stopped.
func (d *DebridAccounts) wait(r *restoreRun, from, to restoreState, goesOn time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if r.state == from {
		r.state, r.goesOn = to, goesOn
	}
}

// end settles a restore and offers what it left. When the server ends it,
// its note stays: the next start of the server tells of it. Others read the log, and an
// error can say what the service said of a torrent: the log has its code alone. The rows
// that are left have the reason.
func (d *DebridAccounts) end(r *restoreRun, p restorePreview, server bool, err error) {
	if !server {
		d.unmark() // before another restore can begin and write its own
	}
	if state, err, left := d.settle(r, p, server, err); state == restoreFailed {
		d.log.Warn("Account restore ended early", "component", "admin", "provider", r.account, "left", left, "code", problemOf(err).Code)
	}
}

func (d *DebridAccounts) settle(r *restoreRun, p restorePreview, server bool, err error) (state restoreState, why error, left int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	stopped, crashed := r.state == restoreStopping, errors.Is(err, errRestoreCrashed)
	r.cancel, r.ended, r.goesOn = nil, d.backups.now(), time.Time{}
	switch {
	case server:
		// Also with every row decided: an add cut off here is unclear.
		r.state = restoreInterrupted
		return r.state, nil, r.remaining
	case crashed || errors.Is(err, errRestoreUnrecorded):
		r.state, r.err = restoreFailed, err
	case r.remaining == 0:
		// Every row has its outcome, whatever else went wrong.
		r.state = restoreFinished
	case stopped:
		r.state = restoreStopped
	default:
		r.state, r.err = restoreFailed, err
	}
	// After a crash nobody knows what p is worth, and the plan of another
	// account is worth nothing.
	if !crashed && len(p.open) > 0 && !errors.Is(err, debrid.ErrRestoreAccount) {
		r.token, _ = d.backups.goOn(p, r.ended)
	}
	return r.state, r.err, r.remaining
}

// asked takes in what became of a row, and leaves an entry in the audit log
// when the account was changed for it or the torrent is back. The entry is
// written before the next request; without it the restore ends.
func (d *DebridAccounts) asked(ctx context.Context, access Access, r *restoreRun, step restoreStep) error {
	i, row := step.index, step.row
	d.mu.Lock()
	if old := r.rows[i].Outcome; r.outcomes[old] > 1 {
		r.outcomes[old]--
	} else {
		delete(r.outcomes, old)
	}
	r.outcomes[row.Outcome]++
	r.rows[i] = row
	if step.sent {
		r.sent++
	}
	if !step.open {
		r.remaining--
	}
	before, known := r.logged[i]
	added := row.Outcome == string(debrid.RestoreAdded)
	tell := step.sent || step.asked || step.selected || before != row.Outcome && (known || added)
	account := r.account
	d.mu.Unlock()
	if !tell {
		return nil
	}
	label := "Asked a debrid account for a torrent"
	switch {
	case added:
		label = "Put a torrent back on a debrid account"
	case !step.sent && !step.asked && step.selected:
		label = "Chose the files of a torrent on a debrid account"
	}
	// Strings always encode.
	details, _ := json.Marshal(map[string]string{"hash": row.Hash, "account": account, "accountId": r.provider, "outcome": row.Outcome})
	entry := auditlog.Entry{Category: "provider", Action: auditlog.AccountRestoreAction, Label: label, Actor: "owner", ActorID: access.OwnerID, Target: row.Filename, Details: details}
	// Also when the restore is stopped right now.
	ctx, cancel := context.WithTimeout(store.WithBackgroundDB(context.WithoutCancel(ctx)), 5*time.Second)
	defer cancel()
	var err error
	if len(details) > auditlog.MaxDetailsBytes {
		err = errors.New("the entry is too large") // the log would leave the details out
	} else if err = d.audit.Add(ctx, entry); err != nil {
		d.audit.Record(entry) // the log's own writer may still manage
	}
	if err != nil {
		d.log.Warn("An account restore could not write to the audit log", "component", "admin", "provider", r.account, "err", err)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if err == nil {
		r.logged[i] = row.Outcome
		return nil
	}
	r.unrecorded = &restoreRow{i, row}
	return errRestoreUnrecorded
}

// restoreMark is the note of a restore under way in the data directory. It
// goes when the restore ends, so one that is left tells of a restore that
// the server's end interrupted.
type restoreMark struct {
	Provider string    `json:"provider"`
	Started  time.Time `json:"started"`
	Chosen   int       `json:"chosen"`
}

const maxRestoreMark = 4 << 10

// readRestoreMark is the one rule for a note, for who writes it and who reads
// it.
func readRestoreMark(data []byte) (m restoreMark, ok bool) {
	return m, len(data) <= maxRestoreMark && json.Unmarshal(data, &m) == nil && m.Provider != "" && m.Chosen >= 1 && m.Chosen <= maxAccountRows && !m.Started.IsZero()
}

// markPath is "" when the server has no data directory.
func (d *DebridAccounts) markPath() string {
	if d.backups.dir == "" {
		return ""
	}
	return filepath.Join(d.backups.dir, "restore-under-way")
}

// mark notes that r is under way. A note that could not be read later is an
// error too. An older note stays unless the new one is written.
func (d *DebridAccounts) mark(r *restoreRun) error {
	d.note.Lock()
	defer d.note.Unlock()
	path := d.markPath()
	data, err := json.Marshal(restoreMark{r.provider, r.started, len(r.chosen)})
	if err == nil {
		if _, ok := readRestoreMark(data); path == "" || !ok {
			err = errors.New("there is no place for it, or it is too large")
		}
	}
	if err == nil {
		if err = os.MkdirAll(d.backups.dir, 0o700); err == nil {
			err = d.backups.write(path, data)
		}
	}
	if err != nil {
		d.log.Warn("An account restore could not be noted", "component", "admin", "err", err)
		return errRestoreUnmarked
	}
	return nil
}

func (d *DebridAccounts) unmark() {
	path := d.markPath()
	if path == "" {
		return
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		d.log.Warn("The note of an account restore could not be removed", "component", "admin", "err", err)
	}
}

// marked is what a server that has run no restore yet can say. A note that
// cannot be read still tells that there was one.
func (d *DebridAccounts) marked() restoreStatus {
	path := d.markPath()
	if path == "" {
		return restoreStatus{state: restoreNone}
	}
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return restoreStatus{state: restoreNone}
	}
	out := restoreStatus{state: restoreInterrupted}
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > maxRestoreMark {
		return out
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	m, ok := readRestoreMark(data)
	if !ok {
		return out
	}
	out.provider, out.account, out.started, out.chosen = m.Provider, cmp.Or(d.accountName(m.Provider), m.Provider), m.Started, m.Chosen
	return out
}
