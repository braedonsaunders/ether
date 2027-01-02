package watchlist

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// Membership reads one viewer/title pair across current watchlist sources.
// The latest stored source timestamp matches Items' existing ordering. It is
// an observation or import time, not the title's date added and not
// necessarily the upstream addition time. A zero timestamp is unknown rather
// than the Unix epoch.
func (s *Service) Membership(ctx context.Context, userID int64, key core.RatingKey) (bool, *time.Time, error) {
	if userID <= 0 || !key.Valid() {
		return false, nil, core.ErrUnauthorized
	}
	change, waits := s.waiting(userID)[key.String()]
	if waits && !change.On {
		return false, nil, nil
	}
	var count, manual int
	var added sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*),MAX(added),COUNT(CASE WHEN source='manual' THEN 1 END) FROM watchlist_items WHERE user_id=? AND item_key=?`, userID, key).Scan(&count, &added, &manual)
	if err != nil {
		return false, nil, err
	}
	if waits && manual == 0 {
		at := time.Unix(change.At.Unix(), 0).UTC()
		return true, &at, nil
	}
	if count == 0 {
		return false, nil, nil
	}
	if !added.Valid || added.Int64 <= 0 {
		return true, nil, nil
	}
	at := time.Unix(added.Int64, 0).UTC()
	return true, &at, nil
}

// ContainsForAnyViewer reports whether either title is on at least one watchlist.
func (s *Service) ContainsForAnyViewer(ctx context.Context, key, parent core.RatingKey) bool {
	var found bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM watchlist_items WHERE item_key IN (?,?))`, key, parent).Scan(&found)
	return err == nil && found
}

// MembershipPage reads the newest source record per saved title. A source name
// breaks ties within a title; it never changes the title's place in the list.
func (s *Service) MembershipPage(ctx context.Context, viewer *core.User, offset, limit int, language string) (frontend.PersonalListPage, error) {
	if viewer == nil || viewer.ID <= 0 {
		return frontend.PersonalListPage{}, core.ErrUnauthorized
	}
	if offset < 0 || limit < 1 || limit > 200 || offset > int(^uint(0)>>1)-limit {
		return frontend.PersonalListPage{}, core.ErrNotAvailable
	}
	waiting := s.waiting(viewer.ID)
	read, from := limit+1, offset
	if len(waiting) > 0 {
		read, from = math.MaxInt32, 0 // the page is cut from the whole list
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT w.item_key,w.title,EXISTS (
			SELECT 1 FROM watchlist_items ready
			WHERE ready.user_id=w.user_id AND ready.item_key=w.item_key AND ready.available>0
		) FROM watchlist_items w
		WHERE w.user_id=? AND NOT EXISTS (
			SELECT 1 FROM watchlist_items other
			WHERE other.user_id=w.user_id AND other.item_key=w.item_key
			AND (other.added>w.added OR (other.added=w.added AND other.source<w.source))
		)
		ORDER BY w.added DESC,w.item_key,w.source LIMIT ? OFFSET ?`, viewer.ID, read, from)
	if err != nil {
		return frontend.PersonalListPage{}, err
	}
	defer rows.Close()
	var next int
	type saved struct {
		key       core.RatingKey
		raw       string
		title     core.Title
		available bool
	}
	var list []saved
	for rows.Next() {
		var item saved
		if err := rows.Scan(&item.key, &item.raw, &item.available); err != nil {
			return frontend.PersonalListPage{}, err
		}
		list = append(list, item)
	}
	if err := rows.Err(); err != nil {
		return frontend.PersonalListPage{}, err
	}
	if len(waiting) > 0 {
		added, gone, err := s.waitingItems(ctx, viewer.ID, waiting, 0)
		if err != nil {
			return frontend.PersonalListPage{}, err
		}
		front := make([]saved, len(added))
		for i, item := range added {
			front[i] = saved{key: item.Title.Key, title: item.Title, available: !item.AvailableAt.IsZero()}
		}
		list = append(front, slices.DeleteFunc(list, func(item saved) bool { return gone[item.key] })...)
		list = list[min(offset, len(list)):]
	}
	if len(list) > limit {
		list = list[:limit]
		next = offset + limit
	}
	for i := range list {
		if list[i].raw == "" {
			continue
		}
		if err := json.Unmarshal([]byte(list[i].raw), &list[i].title); err != nil {
			return frontend.PersonalListPage{}, err
		}
	}
	titles := make([]savedTitle, 0, len(list))
	for _, item := range list {
		if item.title.Key == item.key {
			titles = append(titles, savedTitle{item.title, item.available})
		}
	}
	page := s.membershipPage(ctx, viewer, titles, language)
	page.NextOffset = next
	return page, nil
}

type savedTitle struct {
	title     core.Title
	available bool
}

// membershipPage keeps the saved titles the viewer may see.
func (s *Service) membershipPage(ctx context.Context, viewer *core.User, read []savedTitle, language string) frontend.PersonalListPage {
	page := frontend.PersonalListPage{Titles: map[core.RatingKey]core.Title{}, Badges: map[core.RatingKey]string{}}
	labels, now := watchlistLabels(language), s.o.Now()
	// The page's titles are checked against one read of policy evidence.
	titles := make([]core.Title, len(read))
	for i := range read {
		titles[i] = read[i].title
	}
	policyCtx := s.policyFor(ctx, viewer, titles)
	for _, item := range read {
		title, key := item.title, item.title.Key
		if !s.allowedForSet(policyCtx, viewer, &title) {
			continue
		}
		page.Keys = append(page.Keys, key)
		page.Titles[key] = title
		if !item.available || !title.IsReleased(now) {
			page.Badges[key] = labels.badge
		}
	}
	return page
}

// MembershipTitles reads the given saved titles under the same viewer policy
// as MembershipPage, with what the viewer has just added or taken off.
func (s *Service) MembershipTitles(ctx context.Context, viewer *core.User, keys []core.RatingKey) (frontend.PersonalListPage, error) {
	if viewer == nil || viewer.ID <= 0 {
		return frontend.PersonalListPage{}, core.ErrUnauthorized
	}
	if len(keys) == 0 {
		return frontend.PersonalListPage{}, nil
	}
	args := []any{viewer.ID}
	for _, key := range keys {
		args = append(args, key)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT item_key,title FROM watchlist_items w WHERE user_id=? AND item_key IN (?`+strings.Repeat(",?", len(keys)-1)+`)
		AND NOT EXISTS (
			SELECT 1 FROM watchlist_items other
			WHERE other.user_id=w.user_id AND other.item_key=w.item_key
			AND (other.added>w.added OR (other.added=w.added AND other.source<w.source))
		)`, args...)
	if err != nil {
		return frontend.PersonalListPage{}, err
	}
	defer rows.Close()
	var read []savedTitle
	for rows.Next() {
		var key core.RatingKey
		var raw string
		if err := rows.Scan(&key, &raw); err != nil {
			return frontend.PersonalListPage{}, err
		}
		var title core.Title
		if err := json.Unmarshal([]byte(raw), &title); err != nil {
			return frontend.PersonalListPage{}, err
		}
		if title.Key == key {
			read = append(read, savedTitle{title: title})
		}
	}
	if err := rows.Err(); err != nil {
		return frontend.PersonalListPage{}, err
	}
	if waiting := s.waiting(viewer.ID); len(waiting) > 0 {
		added, gone, err := s.waitingItems(ctx, viewer.ID, waiting, 0)
		if err != nil {
			return frontend.PersonalListPage{}, err
		}
		read = slices.DeleteFunc(read, func(item savedTitle) bool { return gone[item.title.Key] })
		for _, item := range added {
			if slices.Contains(keys, item.Title.Key) {
				read = append(read, savedTitle{title: item.Title})
			}
		}
	}
	return s.membershipPage(ctx, viewer, read, ""), nil
}

// TitleKeys lists up to n of a viewer's watchlisted movies and shows, newest
// first, and whether that is all of them. What still waits to be stored counts.
func (s *Service) TitleKeys(ctx context.Context, userID int64, n int) ([]core.RatingKey, bool, error) {
	if n <= 0 {
		return nil, false, nil
	}
	listable := func(key core.RatingKey) bool {
		return key.Kind() == core.KindMovie || key.Kind() == core.KindShow
	}
	type added struct {
		key core.RatingKey
		at  time.Time
	}
	waiting := s.waiting(userID)
	var fresh []added
	for subject, change := range waiting {
		if key, err := core.ParseRatingKey(subject); err == nil && change.On && listable(key) {
			fresh = append(fresh, added{key, change.At})
		}
	}
	slices.SortFunc(fresh, func(a, b added) int { return cmp.Or(b.at.Compare(a.at), cmp.Compare(a.key, b.key)) })
	keys := make([]core.RatingKey, 0, min(n, 64))
	for _, add := range fresh {
		if len(keys) == n {
			return keys, false, nil
		}
		keys = append(keys, add.key)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT item_key FROM watchlist_items WHERE user_id=?
		GROUP BY item_key ORDER BY MAX(added) DESC, item_key LIMIT ?`, userID, n+len(waiting)+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			return nil, false, err
		}
		if _, waits := waiting[key.String()]; waits || !listable(key) {
			continue
		}
		if len(keys) == n {
			return keys, false, nil
		}
		keys = append(keys, key)
	}
	return keys, true, rows.Err()
}
