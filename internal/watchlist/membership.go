package watchlist

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"slices"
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
	page := frontend.PersonalListPage{Titles: map[core.RatingKey]core.Title{}, Badges: map[core.RatingKey]string{}}
	labels, now := watchlistLabels(language), s.o.Now()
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
		page.NextOffset = offset + limit
	}
	for i := range list {
		if list[i].raw == "" {
			continue
		}
		if err := json.Unmarshal([]byte(list[i].raw), &list[i].title); err != nil {
			return frontend.PersonalListPage{}, err
		}
	}
	list = slices.DeleteFunc(list, func(item saved) bool { return item.title.Key != item.key })
	// The page's titles are checked against one read of policy evidence.
	titles := make([]core.Title, len(list))
	for i := range list {
		titles[i] = list[i].title
	}
	policyCtx := s.policyFor(ctx, viewer, titles)
	for _, item := range list {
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
	return page, nil
}
