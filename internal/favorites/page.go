package favorites

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A title favorite records what it is (its role: "movie", "show", "track",
// "album", "artist", "book" …) when it is set, so a viewer's likes list by
// role from one index range: Liked Songs never reads a movie, and nothing
// reads the library.
func init() {
	store.Register("favorites", 5, `CREATE INDEX favorites_untyped_title ON favorites_items(subject_id) WHERE kind='title' AND role='';`)
	store.Register("favorites", 2, `
ALTER TABLE favorites_items ADD COLUMN role TEXT NOT NULL DEFAULT '';
CREATE INDEX favorites_role ON favorites_items(viewer_id,kind,role,sort_order,added_at DESC,subject_id);
`)
}

// MaxPageLimit bounds one page of a role list.
const MaxPageLimit = 200

// PageQuery asks for one page of a viewer's favorites of one role, in the
// viewer's order (newest first unless they reordered their Favorites).
type PageQuery struct {
	Kind   Kind
	Role   string
	Cursor string
	Limit  int
}

// Page is one page of favorites. Total counts the viewer's favorites of the
// role (an index range bounded by the viewer's own likes), Next continues.
type Page struct {
	Entries []Entry
	Next    string
	Total   int
}

var ErrBadCursor = errors.New("favorites: bad cursor")

func roleOf(ctx context.Context, o Options, subject Subject) string {
	if subject.Kind != KindTitle || o.TitleRole == nil {
		return ""
	}
	key, err := core.ParseRatingKey(subject.ID)
	if err != nil {
		return ""
	}
	return o.TitleRole(ctx, key)
}

// RepairTitleRoles fills missing roles for just the items whose metadata
// was published. Blank rows are located through the title key index.
func (s *Service) RepairTitleRoles(ctx context.Context, keys []core.RatingKey) error {
	if s.o.TitleRole == nil || len(keys) == 0 {
		return nil
	}
	for start := 0; start < len(keys); start += 200 {
		chunk := keys[start:min(start+200, len(keys))]
		args := make([]any, len(chunk))
		for i, key := range chunk {
			args[i] = key.String()
		}
		rows, err := s.o.DB.QueryContext(ctx, `SELECT DISTINCT subject_id FROM favorites_items
			WHERE kind='title' AND role='' AND subject_id IN (`+store.Placeholders(len(chunk))+`)`, args...)
		if err != nil {
			return err
		}
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if err := s.repairRoles(ctx, ids); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) repairRoles(ctx context.Context, ids []string) error {
	for _, id := range ids {
		role := roleOf(ctx, s.o, Subject{Kind: KindTitle, ID: id})
		if role == "" {
			continue
		}
		res, err := s.o.DB.ExecContext(ctx, `UPDATE favorites_items SET role=?
			WHERE kind='title' AND subject_id=? AND role=''`, role, id)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n > 0 {
			s.gen.Add(1)
		}
	}
	return nil
}

// BackfillRoles assigns roles to title favorites written before roles were recorded.
func (s *Service) BackfillRoles(ctx context.Context) error {
	if s.o.TitleRole == nil {
		return nil
	}
	const batch = 200
	after := ""
	for {
		query := `SELECT DISTINCT subject_id FROM favorites_items
			WHERE kind='title' AND role='' AND subject_id>?`
		rows, err := s.o.DB.QueryContext(ctx, query+" ORDER BY subject_id LIMIT ?", after, batch)
		if err != nil {
			return err
		}
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if err := s.repairRoles(ctx, ids); err != nil {
			return err
		}
		if len(ids) < batch {
			return nil
		}
		after = ids[len(ids)-1]
	}
}

type cursor struct {
	order int64
	added int64
	id    string
}

func (c cursor) String() string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(c.order, 10) + "|" + strconv.FormatInt(c.added, 10) + "|" + c.id))
}

func parseCursor(raw string) (cursor, bool, error) {
	if raw == "" {
		return cursor{}, false, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return cursor{}, false, ErrBadCursor
	}
	parts := strings.SplitN(string(b), "|", 3)
	if len(parts) != 3 {
		return cursor{}, false, ErrBadCursor
	}
	order, err1 := strconv.ParseInt(parts[0], 10, 64)
	added, err2 := strconv.ParseInt(parts[1], 10, 64)
	if err1 != nil || err2 != nil || parts[2] == "" {
		return cursor{}, false, ErrBadCursor
	}
	return cursor{order, added, parts[2]}, true, nil
}

// Page lists one page of the viewer's favorites of one role. Each page reads
// at most a few index ranges of the viewer's own favorites of that role and
// checks only the subjects it returns.
func (s *Service) Page(ctx context.Context, viewer *core.User, q PageQuery) (Page, error) {
	if q.Kind == "" {
		q.Kind = KindTitle
	}
	if viewer == nil || viewer.ID <= 0 || q.Kind != KindTitle || q.Role == "" {
		return Page{}, ErrForbidden
	}
	if q.Limit <= 0 {
		q.Limit = 50
	}
	q.Limit = min(q.Limit, MaxPageLimit)
	active, err := s.o.Active(ctx, viewer.ID)
	if err != nil || active == nil || active.ID != viewer.ID {
		return Page{}, ErrForbidden
	}
	at, has, err := parseCursor(q.Cursor)
	if err != nil {
		return Page{}, err
	}
	var out Page
	waiting := s.waiting(viewer.ID)
	if len(waiting) > 0 {
		return s.pageWithWaiting(ctx, active, q, at, has, waiting)
	}
	if err := s.o.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM favorites_items WHERE viewer_id=? AND kind=? AND role=?`, viewer.ID, string(q.Kind), q.Role).Scan(&out.Total); err != nil {
		return Page{}, err
	}
	// Hidden subjects (a library the viewer lost) are skipped; a few more
	// reads fill the page, never more than four.
	for round := 0; round < 4 && len(out.Entries) < q.Limit; round++ {
		want := q.Limit - len(out.Entries)
		var rows *sql.Rows
		if has {
			rows, err = s.o.DB.QueryContext(ctx, `SELECT subject_id,added_at,sort_order FROM favorites_items WHERE viewer_id=? AND kind=? AND role=?
				AND (sort_order>? OR (sort_order=? AND (added_at<? OR (added_at=? AND subject_id>?))))
				ORDER BY sort_order ASC,added_at DESC,subject_id ASC LIMIT ?`,
				viewer.ID, string(q.Kind), q.Role, at.order, at.order, at.added, at.added, at.id, want+1)
		} else {
			rows, err = s.o.DB.QueryContext(ctx, `SELECT subject_id,added_at,sort_order FROM favorites_items WHERE viewer_id=? AND kind=? AND role=?
				ORDER BY sort_order ASC,added_at DESC,subject_id ASC LIMIT ?`, viewer.ID, string(q.Kind), q.Role, want+1)
		}
		if err != nil {
			return Page{}, err
		}
		var read []cursor
		for rows.Next() {
			var c cursor
			if err := rows.Scan(&c.id, &c.added, &c.order); err != nil {
				rows.Close()
				return Page{}, err
			}
			read = append(read, c)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return Page{}, err
		}
		more := len(read) > want
		if more {
			read = read[:want]
		}
		ids := make([]string, len(read))
		for i, c := range read {
			ids[i] = c.id
		}
		s.preloadTitles(ctx, ids)
		for _, c := range read {
			subject := Subject{Kind: q.Kind, ID: c.id}
			if s.o.Allowed(ctx, active, subject) {
				out.Entries = append(out.Entries, Entry{Subject: subject, AddedAt: time.Unix(0, c.added).UTC()})
			}
		}
		if len(read) > 0 {
			at, has = read[len(read)-1], true
		}
		if !more {
			return out, nil
		}
		if len(out.Entries) >= q.Limit {
			out.Next = at.String()
			return out, nil
		}
	}
	if has {
		out.Next = at.String()
	}
	return out, nil
}

// pageWithWaiting is Page while some of the viewer's changes are not stored yet: it reads the
// whole role and puts those where they will be.
func (s *Service) pageWithWaiting(ctx context.Context, viewer *core.User, q PageQuery, at cursor, has bool, waiting map[string]core.ListChange) (Page, error) {
	rows, err := s.o.DB.QueryContext(ctx, `SELECT subject_id,added_at,sort_order,role FROM favorites_items WHERE viewer_id=? AND kind=?`, viewer.ID, string(q.Kind))
	if err != nil {
		return Page{}, err
	}
	defer rows.Close()
	var all []cursor
	stored, first := map[string]bool{}, int64(1) // the first favorite has the place 0
	for rows.Next() {
		var c cursor
		var role string
		if err := rows.Scan(&c.id, &c.added, &c.order, &role); err != nil {
			return Page{}, err
		}
		if len(stored) == 0 {
			first = c.order
		}
		stored[c.id], first = true, min(first, c.order)
		if change, waits := waiting[waitingName(Subject{q.Kind, c.id})]; role == q.Role && (!waits || change.On) {
			all = append(all, c)
		}
	}
	if err := rows.Err(); err != nil {
		return Page{}, err
	}
	var added []core.ListChange
	for name, change := range waiting {
		if subject, ok := subjectOf(name); ok && subject.Kind == q.Kind && change.On && !stored[subject.ID] {
			change.Subject = subject.ID
			added = append(added, change)
		}
	}
	slices.SortFunc(added, func(a, b core.ListChange) int { return a.At.Compare(b.At) })
	for _, change := range added {
		// Each takes the place before the first, as when it is stored.
		if first--; change.Note == q.Role {
			all = append(all, cursor{first, change.At.UnixNano(), change.Subject})
		}
	}
	after := func(a, b cursor) int {
		return cmp.Or(cmp.Compare(a.order, b.order), cmp.Compare(b.added, a.added), cmp.Compare(a.id, b.id))
	}
	slices.SortFunc(all, after)
	out := Page{Total: len(all)}
	ids := make([]string, len(all))
	for i, c := range all {
		ids[i] = c.id
	}
	s.preloadTitles(ctx, ids)
	for i, c := range all {
		if has && after(c, at) <= 0 {
			continue
		}
		subject := Subject{q.Kind, c.id}
		if s.o.Allowed(ctx, viewer, subject) {
			out.Entries = append(out.Entries, Entry{subject, time.Unix(0, c.added).UTC()})
		}
		if len(out.Entries) == q.Limit && i+1 < len(all) {
			out.Next = c.String()
			break
		}
	}
	return out, nil
}
