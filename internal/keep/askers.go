package keep

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// hereSQL is whether the title of a request r has a copy that can be played: a film, or
// something of a show. It is what the kept list says (keep_list).
var hereSQL = fmt.Sprintf(`EXISTS(SELECT 1 FROM keep_titles k JOIN keep_list i ON i.keep_id=k.id WHERE k.title_key=r.title_key AND i.status=%[1]d
 UNION ALL SELECT 1 FROM keep_titles k JOIN keep_reasons m ON m.reason='monitor' AND m.source=CAST(k.id AS TEXT) JOIN keep_list i ON i.keep_id=m.keep_id WHERE k.title_key=r.title_key AND i.status=%[1]d)`, StatusReady)

// OwnRequest is what a viewer sees of what they asked for.
type OwnRequest struct {
	Title   core.RatingKey
	State   RequestState
	Here    bool // approved, and there is something to play
	Word    string
	AskedAt time.Time
}

// OwnRequests are up to n of a viewer's own requests, the latest first.
func (s *Store) OwnRequests(ctx context.Context, viewer int64, n int) (out []OwnRequest, err error) {
	if err := s.requestsReady(ctx); err != nil {
		if errors.Is(err, ErrPending) {
			err = nil
		}
		return nil, err
	}
	return out, s.each(ctx, `SELECT r.title_key,p.state,p.state='approved' AND `+hereSQL+`,p.word,p.asked_at FROM keep_request_people p JOIN keep_requests r ON r.id=p.request_id
 WHERE p.viewer_id=? ORDER BY p.asked_at DESC,r.id DESC`+limit(n), func(rows *sql.Rows) error {
		var q OwnRequest
		var asked int64
		err := rows.Scan(&q.Title, &q.State, &q.Here, &q.Word, &asked)
		q.AskedAt = fromMS(asked)
		out = append(out, q)
		return err
	}, viewer)
}

// TellAskers has tell say to each viewer, once, that what they asked for is here or was
// refused. It is noted before it is told, so that nothing is told twice, and an answer
// that could not be told, or that nobody wants to hear, is over with that. The rest of a
// request does not change by it, so it takes no lock of theirs.
func (s *Store) TellAskers(ctx context.Context, tell func(ctx context.Context, viewer int64, q OwnRequest) error) error {
	if err := s.requestsReady(ctx); err != nil {
		if errors.Is(err, ErrPending) {
			err = nil
		}
		return err
	}
	type one struct {
		OwnRequest
		request, viewer, answered int64
	}
	var due []one
	if err := s.each(ctx, `SELECT p.request_id,p.viewer_id,p.answered_at,r.title_key,p.state,p.word FROM keep_request_people p JOIN keep_requests r ON r.id=p.request_id
 WHERE p.told=0 AND (p.state='declined' OR p.state='approved' AND `+hereSQL+`) ORDER BY p.answered_at,p.request_id,p.viewer_id LIMIT 100`, func(rows *sql.Rows) error {
		var o one
		err := rows.Scan(&o.request, &o.viewer, &o.answered, &o.Title, &o.State, &o.Word)
		o.Here = o.State == RequestApproved
		due = append(due, o)
		return err
	}); err != nil || len(due) == 0 {
		return err
	}
	var failed []error
	for _, o := range due {
		at, err := s.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		n, err := changedRows(s.db.ExecContext(ctx, `UPDATE keep_request_people SET told=? WHERE request_id=? AND viewer_id=? AND told=0 AND state=? AND answered_at=?`, ms(at), o.request, o.viewer, o.State, o.answered))
		if err != nil {
			return err
		}
		if n == 0 {
			continue
		}
		if err := tell(ctx, o.viewer, o.OwnRequest); err != nil {
			failed = append(failed, err)
		}
		if ctx.Err() != nil {
			break
		}
	}
	return errors.Join(failed...)
}
