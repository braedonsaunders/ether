package keep

import (
	"context"
	"encoding/json"
)

// A person's Search for a film that is not out at home yet is one search. Once a
// source has answered it, the job's resume record has what it found under
// "answer", best first, and the job goes on with that instead of a search of its
// own. The matcher's own record beside it changes with every step.

// Answer is what the search a person asked for found; ok is false while no
// source has answered it.
func (j Job) Answer() (found []Pick, ok bool) {
	var r struct {
		Answer *[]Pick `json:"answer"`
	}
	if j.ResumeRelease == "" || json.Unmarshal([]byte(j.ResumeRelease), &r) != nil || r.Answer == nil {
		return nil, false
	}
	return *r.Answer, true
}

// NoteAnswer writes down, before anything is done with it, what the search j's
// person asked for found. The job's worker goes on with its revision.
func (s *Store) NoteAnswer(ctx context.Context, j Job, found []Pick) error {
	b, err := json.Marshal(append([]Pick{}, found...))
	if err != nil {
		return err
	}
	return changed(s.db.ExecContext(ctx, `UPDATE keep_jobs SET resume_release=? WHERE id=? AND status='running' AND owner_node=?`, withAnswer(j.ResumeRelease, b), j.ID, j.OwnerNode))
}

// KeepAnswer is the resume record next with the answer that old has.
func KeepAnswer(old, next string) string {
	var r struct {
		Answer json.RawMessage `json:"answer"`
	}
	if old == next || old == "" || json.Unmarshal([]byte(old), &r) != nil || r.Answer == nil {
		return next
	}
	return withAnswer(next, r.Answer)
}

func withAnswer(record string, answer json.RawMessage) string {
	m := map[string]json.RawMessage{}
	if record != "" && json.Unmarshal([]byte(record), &m) != nil || m == nil {
		m = map[string]json.RawMessage{}
	}
	m["answer"] = answer
	b, _ := json.Marshal(m)
	return string(b)
}
