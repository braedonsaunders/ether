package availability

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// A feed that has only its newest page.
//
// Many trackers, and what Prowlarr or Jackett make of them, can't be asked for older
// releases: they answer with nothing or with the same page again. What they posted
// between two looks beyond that page is lost, so nothing is kept back for older pages
// there, and their page is read more often instead.
const (
	feedOnePageKey = "availability_feed_one_page:" // behind it stands the feed

	// onePageAgain is after what time such a feed is asked for an older page again.
	onePageAgain = 24 * time.Hour
	// onePagePoll is how often such a feed is read at most.
	onePagePoll = 10 * time.Minute
)

// onePageSince is when a feed has last lost something between two usual looks because it
// has only its newest page.
func (s *Service) onePageSince(ctx context.Context, f core.ReleaseFeed) time.Time {
	if !s.hasCatalogTitles {
		return time.Time{}
	}
	return readStamp(ctx, s.db, feedOnePageKey+f.ID)
}

func (s *Service) hasOnePage(ctx context.Context, f core.ReleaseFeed) bool {
	return f.SinglePage || s.now().Sub(s.onePageSince(ctx, f)) < onePageAgain
}

// noteOnePage remembers such a feed. After a pause of the server its usual looks were
// enough, so that isn't noted.
func (s *Service) noteOnePage(ctx context.Context, f core.ReleaseFeed, c feedCheckpoint) error {
	usual := max(time.Hour, pollInterval(f, s.budgets()))
	if !s.hasCatalogTitles || c.synced == 0 || s.now().Sub(time.Unix(c.synced, 0)) > 2*usual || s.now().Sub(s.onePageSince(ctx, f)) < onePageAgain {
		return nil
	}
	return s.writeStamp(ctx, feedOnePageKey+f.ID, s.now())
}

// hasOlderPages forgets it: an older page came.
func (s *Service) hasOlderPages(ctx context.Context, f core.ReleaseFeed) error {
	if s.onePageSince(ctx, f).IsZero() {
		return nil
	}
	return s.writeStamp(ctx, feedOnePageKey+f.ID, time.Time{})
}

// onePageInterval is how often such a feed is read: with all the pages that it may be
// asked for, but not more often than an owner with numbers of their own wants.
func onePageInterval(f core.ReleaseFeed, budgets config.Availability) time.Duration {
	polls := f.DailyFeedLimit
	if !f.UnlimitedDailyLimit {
		polls = budgets.IndexerAllowance(f.DailyLimit) / 2
		if f.DailyFeedLimit > 0 {
			polls = min(polls, f.DailyFeedLimit)
		}
	}
	interval := onePagePoll
	if budgets.CustomBudgets() {
		interval = max(interval, time.Duration(budgets.PollMinutes)*time.Minute)
	}
	if polls > 0 {
		interval = max(interval, (24*time.Hour+time.Duration(polls)-1)/time.Duration(polls))
	}
	return min(interval, pollInterval(f, budgets))
}

// reachesBack reports that a page of a feed goes back to its last look: with a release
// that was known then or, where an indexer names the same release otherwise every time,
// with releases of which half are as old as the last known. Both dates are the feed's
// own, so a wrong clock makes no difference. Without dates only a full page tells that
// something is missing.
func (s *Service) reachesBack(ctx context.Context, f core.ReleaseFeed, c feedCheckpoint, page []core.Release, full bool) (bool, error) {
	last, look := c.target, c.synced
	if last == bootstrapTarget {
		last, look = c.bridge, s.now().Unix()-1
	}
	if last == "" {
		last = c.head
	}
	ids := []string{last}
	for _, r := range page {
		ids = append(ids, r.ID)
	}
	known, err := s.seenItems(ctx, f.ID, ids, false)
	if err != nil {
		return false, err
	}
	for _, r := range page {
		if row, ok := known[r.ID]; ok && row.seen <= look {
			return true, nil
		}
	}
	at, err := s.feedItemDate(ctx, f.ID, last)
	if err != nil {
		return false, err
	}
	if at.IsZero() && c.synced > 0 {
		at = time.Unix(c.synced, 0)
	}
	dated, older := 0, 0
	for _, r := range page {
		if r.PubDate.IsZero() {
			continue
		}
		dated++
		if !r.PubDate.After(at) {
			older++
		}
	}
	if at.IsZero() || dated == 0 {
		return !full, nil
	}
	return older*2 >= len(page), nil
}

// feedItemDate is the date that a feed gave a release, zero if nobody knows.
func (s *Service) feedItemDate(ctx context.Context, source, id string) (time.Time, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT payload FROM availability_feed_items WHERE id=? AND source_id=?`, id, source)
	if err != nil {
		return time.Time{}, err
	}
	defer rows.Close()
	var at time.Time
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return time.Time{}, err
		}
		if r, err := s.decode(raw); err == nil {
			at = r.PubDate
		}
	}
	return at, rows.Err()
}
