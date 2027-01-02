package migrate

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// jobRecall is how long a finished job is still shown to a page that asks
// again, for example after a reload.
const jobRecall = 30 * time.Minute

// ImportStatus is the owner-facing import job. A large import runs longer than
// a request should, and the page asks for it again until it is done.
type ImportStatus struct {
	ID     string `json:"id"` // the reviewed plan
	Status string `json:"status"`
	// Done and Total count the titles written. Total is 0 until it is known.
	Done  int   `json:"done"`
	Total int   `json:"total"`
	Plan  *Plan `json:"plan,omitempty"`
}

// Jobs is what a viewer's page picks up when it opens.
type Jobs struct {
	Preview *PreviewStatus `json:"preview,omitempty"`
	Import  *ImportStatus  `json:"import,omitempty"`
}

// importJob is guarded by Service.jobsMu.
type importJob struct {
	status  ImportStatus
	plan    Plan
	source  string
	viewers map[int64]bool
	updated time.Time
}

// snapshot copies the job. The plan can hold thousands of records, so a poll
// of a running import does not carry it.
func (j *importJob) snapshot(withPlan bool) ImportStatus {
	st := j.status
	if withPlan || st.Status == "done" {
		plan := j.plan
		st.Plan = &plan
	}
	return st
}

func planSource(p Plan) string {
	if strings.HasPrefix(p.Source, "csv:") {
		return "csv"
	}
	return "plex"
}

func planViewers(p Plan) map[int64]bool {
	out := map[int64]bool{}
	for _, v := range p.Viewers {
		out[v.LocalUserID] = true
	}
	for _, it := range p.Items {
		out[it.Viewer] = true
	}
	for _, l := range p.Lists {
		out[l.Viewer] = true
	}
	return out
}

func (s *Service) storedPlan(ctx context.Context, id string) (Plan, error) {
	var p Plan
	var document string
	var imported bool
	err := s.db.QueryRowContext(ctx, `SELECT document,imported FROM migrate_plans WHERE id=?`, id).Scan(&document, &imported)
	if err != nil {
		return p, err
	}
	if err := json.Unmarshal([]byte(document), &p); err != nil {
		return p, err
	}
	p.Imported = imported
	return p, nil
}

// A running import holds this lock, so that the other nodes of a cluster can
// tell that it runs. Only the node doing it knows how far it is.
func importLock(id string) string { return "migrate:import-job:" + id }

// StartImport imports a reviewed plan in the background. Asking again while it
// runs, here or on another node, answers with the running import.
func (s *Service) StartImport(ctx context.Context, id string) (ImportStatus, error) {
	p, err := s.storedPlan(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return ImportStatus{}, errors.New("this preview is no longer available; preview the import again")
	}
	if err != nil {
		return ImportStatus{}, err
	}
	if st, ok := s.runningImport(id); ok {
		return st, nil
	}
	unlock, acquired, err := store.TrySessionLock(ctx, s.db, importLock(id))
	if err != nil {
		return ImportStatus{}, err
	}
	if !acquired {
		return ImportStatus{ID: id, Status: "running", Plan: &p}, nil
	}
	if unlock == nil {
		unlock = func() {} // SQLite: one node, and its own jobs
	}
	s.jobsMu.Lock()
	defer s.jobsMu.Unlock()
	if job := s.imports[id]; job != nil && job.status.Status == "running" {
		unlock()
		return job.snapshot(true), nil
	}
	if err := s.jobsCtx.Err(); err != nil {
		unlock()
		return ImportStatus{}, err
	}
	for old, job := range s.imports {
		if job.status.Status != "running" && time.Since(job.updated) > jobRecall {
			delete(s.imports, old)
		}
	}
	job := &importJob{status: ImportStatus{ID: id, Status: "running"}, plan: p, source: planSource(p), viewers: planViewers(p), updated: time.Now()}
	if s.imports == nil {
		s.imports = map[string]*importJob{}
	}
	s.imports[id] = job
	s.running.Add(1)
	go s.runImport(job, id, unlock)
	return job.snapshot(true), nil
}

func (s *Service) runningImport(id string) (ImportStatus, bool) {
	s.jobsMu.Lock()
	defer s.jobsMu.Unlock()
	if job := s.imports[id]; job != nil && job.status.Status == "running" {
		return job.snapshot(true), true
	}
	return ImportStatus{}, false
}

func (s *Service) runImport(job *importJob, id string, unlock func()) {
	defer s.running.Done()
	p, err := s.importPlan(s.jobsCtx, id, func(done, total int) {
		s.jobsMu.Lock()
		job.status.Done, job.status.Total = done, total
		s.jobsMu.Unlock()
	})
	unlock()
	s.jobsMu.Lock()
	job.updated = time.Now()
	if err != nil {
		job.status.Status = "error"
	} else {
		job.status.Status, job.plan = "done", p
	}
	s.jobsMu.Unlock()
	if err != nil {
		s.logError("import failed", "plan", id, "err", err)
		return
	}
	s.logInfo("import finished", "plan", id, "items", len(p.Items), "history", len(p.History))
}

// ImportStatus reports one import, without its plan while it runs. A node that
// does not have the job, or only a failed try of its own, answers from the
// database: another node may run it or have finished it. sql.ErrNoRows means
// there is no such plan.
func (s *Service) ImportStatus(ctx context.Context, id string) (ImportStatus, error) {
	s.jobsMu.Lock()
	if job := s.imports[id]; job != nil && job.status.Status != "error" {
		st := job.snapshot(false)
		s.jobsMu.Unlock()
		return st, nil
	}
	s.jobsMu.Unlock()
	// The lock is asked first: an import that ends in between has by then
	// marked its plan.
	held, err := store.SessionLocked(ctx, s.db, []string{importLock(id)})
	if err != nil {
		return ImportStatus{}, err
	}
	p, err := s.storedPlan(ctx, id)
	if err != nil {
		return ImportStatus{}, err
	}
	switch {
	case p.Imported:
		return ImportStatus{ID: id, Status: "done", Plan: &p}, nil
	case held:
		return ImportStatus{ID: id, Status: "running"}, nil
	}
	return ImportStatus{ID: id, Status: "error"}, nil
}

// ViewerJobs returns the latest preview and import of one kind ("plex" or
// "csv") for a viewer, so a reloaded page can go on showing them.
func (s *Service) ViewerJobs(viewer int64, source string) Jobs {
	var out Jobs
	s.jobsMu.Lock()
	var latest *importJob
	for _, job := range s.imports {
		if job.source != source || !job.viewers[viewer] ||
			(job.status.Status != "running" && time.Since(job.updated) > jobRecall) {
			continue
		}
		if latest == nil || job.status.Status == "running" || (latest.status.Status != "running" && job.updated.After(latest.updated)) {
			latest = job
		}
	}
	if latest != nil {
		st := latest.snapshot(true)
		out.Import = &st
	}
	var preview *previewJob
	if source == "plex" {
		preview = s.previews[viewer]
	}
	s.jobsMu.Unlock()
	if preview != nil {
		preview.mu.Lock()
		keep := preview.status == "running" || time.Since(preview.updated) <= jobRecall
		preview.mu.Unlock()
		if keep {
			st := preview.snapshot()
			out.Preview = &st
		}
	}
	return out
}

// forgetImports drops a viewer's finished imports once a new preview replaces
// what they showed. The caller holds jobsMu.
func (s *Service) forgetImports(viewer int64, source string) {
	for id, job := range s.imports {
		if job.source == source && job.viewers[viewer] && job.status.Status != "running" {
			delete(s.imports, id)
		}
	}
}

// Close cancels and joins running imports before the database closes. An
// import is one transaction, so a cancelled one leaves nothing behind.
func (s *Service) Close() {
	if s == nil {
		return
	}
	s.jobsMu.Lock()
	s.jobsCancel()
	s.jobsMu.Unlock()
	s.running.Wait()
}
