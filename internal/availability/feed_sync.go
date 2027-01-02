package availability

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/store"
)

// With a tail, offset is the last covered row relative to the walk's head.
// Without a tail, offset is the next row to request.
type feedCursor struct {
	tail   string
	offset int
}

// errFeedEmptied is an empty answer from a feed that had releases.
var errFeedEmptied = fmt.Errorf("the feed lists nothing where it had releases: %w", core.ErrSourceUnavailable)

func (c feedCursor) resume(size int) int {
	if c.tail == "" {
		return c.offset
	}
	// Leave room for an unseen row after the saved boundary when possible.
	return max(0, c.offset-min(50, size/2, max(0, size-2)))
}

// During a burst, front walks toward bridge while the older cursor stays
// relative to bridge. On reaching it, rebase the older cursor and rejoin it.
type feedCheckpoint struct {
	head, target, bridge string
	feedCursor
	front           feedCursor
	oldest, started int64
	synced          int64
	stored          bool
}

func (c *feedCheckpoint) cursor() *feedCursor {
	if c.bridge != "" {
		return &c.front
	}
	return &c.feedCursor
}

const (
	bootstrapTarget = "__ether_recent_history__"
	feedCatchingUp  = "Catching up on recent releases; progress is saved and fresh arrivals are polled first"
	feedGaveUp      = "Some older releases were skipped"
	feedSearched    = feedGaveUp + "; a search still finds them"

	// feedGapEnd is how long a gap is being filled, and feedHistoryEnd the same for the
	// first walk through what was posted before. An indexer that posts more than may be
	// asked of it never lets a gap close, and all that is asked for it is missing for
	// what comes in new.
	feedGapEnd     = 48 * time.Hour
	feedHistoryEnd = 14 * 24 * time.Hour
	// feedRescan is how long a walk begins anew when it doesn't find its place again.
	// Where the pages keep shifting it would never come further.
	feedRescan = time.Hour
)

// open is how long the walk has been under way.
func (c feedCheckpoint) open(now time.Time) time.Duration {
	if c.target == "" || c.started == 0 {
		return 0
	}
	return now.Sub(time.Unix(c.started, 0))
}

// over reports a walk that has had its time.
func (c feedCheckpoint) over(now time.Time) bool {
	if c.target == bootstrapTarget {
		return c.open(now) >= feedHistoryEnd
	}
	return c.open(now) >= feedGapEnd
}

func (s *Service) checkpoint(ctx context.Context, f core.ReleaseFeed) (feedCheckpoint, error) {
	var c feedCheckpoint
	var gap int
	err := s.db.QueryRowContext(ctx, `SELECT anchor,catchup_target,catchup_tail,catchup_offset,gap,catchup_oldest,catchup_started,synced_at,catchup_bridge,catchup_front_tail,catchup_front_offset FROM availability_feeds WHERE source_id=? AND generation=?`, f.ID, f.Generation).Scan(&c.head, &c.target, &c.tail, &c.offset, &gap, &c.oldest, &c.started, &c.synced, &c.bridge, &c.front.tail, &c.front.offset)
	if errors.Is(err, sql.ErrNoRows) {
		return c, nil
	}
	c.stored = err == nil
	// Old versions advanced past gaps. With catch-up on, recover the recent
	// feed history instead of presenting the lost boundary as proof of
	// complete coverage.
	if gap != 0 && c.target == "" && s.cfg().Availability.CatchUp {
		c.target = bootstrapTarget
	}
	// Turning off history catch-up still leaves any newer gap to finish.
	if c.target == bootstrapTarget && !s.cfg().Availability.CatchUp {
		c.target, c.feedCursor = c.bridge, c.front
		c.bridge, c.front = "", feedCursor{}
	}
	return c, err
}

type feedMatch struct {
	release string
	title   core.RatingKey
}

type feedMatchBatch struct {
	query string
	args  []any
}

func (s *Service) saveCheckpoint(ctx context.Context, f core.ReleaseFeed, c feedCheckpoint, message string, matches []feedMatch, complete bool) error {
	var batches []feedMatchBatch
	for batch := range slices.Chunk(matches, 64) {
		args := make([]any, 0, len(batch)*4)
		for _, match := range batch {
			args = append(args, f.ID, f.Generation, match.release, match.title)
		}
		values := strings.TrimSuffix(strings.Repeat("(?,?,?,?),", len(batch)), ",")
		batches = append(batches, feedMatchBatch{`INSERT INTO availability_feed_matches(source_id,generation,release_id,rating_key) VALUES ` +
			values + ` ON CONFLICT(source_id,generation,release_id,rating_key) DO NOTHING`, args})
	}
	// Match insertion and cursor publication have to commit together:
	// discovered counts only rows this checkpoint actually inserted.
	err := store.RunBackgroundTx(ctx, s.db, func(tx *sql.Tx) error {
		return s.writeCheckpoint(ctx, tx, f, c, message, batches, complete)
	})
	if errors.Is(err, errFeedGenerationMigrated) {
		return nil
	}
	return err
}

func (s *Service) writeCheckpoint(ctx context.Context, tx *sql.Tx, f core.ReleaseFeed, c feedCheckpoint, message string, batches []feedMatchBatch, complete bool) error {
	if err := s.guardLegacyFeedWrite(ctx, tx, f); err != nil {
		return err
	}
	if !c.stored {
		if _, err := tx.ExecContext(ctx, `DELETE FROM availability_feed_matches WHERE source_id=? AND generation<>?`, f.ID, f.Generation); err != nil {
			return err
		}
	}
	var count int64
	for _, batch := range batches {
		result, err := tx.ExecContext(ctx, batch.query, batch.args...)
		if err != nil {
			return err
		}
		inserted, err := result.RowsAffected()
		if err != nil {
			return err
		}
		count += inserted
	}
	synced := int64(0)
	if complete {
		synced = s.now().Unix()
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO availability_feeds(source_id,generation,anchor,checked_at,synced_at,gap,message,discovered,catchup_target,catchup_tail,catchup_offset,catchup_oldest,catchup_started,last_new_at,catchup_bridge,catchup_front_tail,catchup_front_offset) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
 ON CONFLICT(source_id) DO UPDATE SET generation=excluded.generation,anchor=excluded.anchor,checked_at=excluded.checked_at,
 synced_at=CASE WHEN excluded.synced_at>0 THEN excluded.synced_at WHEN availability_feeds.generation<>excluded.generation THEN 0 ELSE availability_feeds.synced_at END,
 gap=excluded.gap,message=excluded.message,discovered=CASE WHEN availability_feeds.generation=excluded.generation THEN availability_feeds.discovered ELSE 0 END+excluded.discovered,
 last_new_at=CASE WHEN excluded.anchor<>'' AND (availability_feeds.anchor<>excluded.anchor OR availability_feeds.generation<>excluded.generation) THEN excluded.checked_at WHEN availability_feeds.generation<>excluded.generation THEN 0 ELSE availability_feeds.last_new_at END,
 catchup_target=excluded.catchup_target,catchup_tail=excluded.catchup_tail,catchup_offset=excluded.catchup_offset,
 catchup_oldest=excluded.catchup_oldest,catchup_started=excluded.catchup_started,
 catchup_bridge=excluded.catchup_bridge,catchup_front_tail=excluded.catchup_front_tail,catchup_front_offset=excluded.catchup_front_offset`, f.ID, f.Generation, c.head, s.now().Unix(), synced, store.BoolInt(c.target != ""), message, count, c.target, c.tail, c.offset, c.oldest, c.started, observedNewAt(c.head, s.now()), c.bridge, c.front.tail, c.front.offset)
	return err
}

func observedNewAt(head string, now time.Time) int64 {
	if head != "" {
		return now.Unix()
	}
	return 0
}

func pageSize(f core.ReleaseFeed) int {
	if f.PageMax >= 1 && f.PageMax <= 100 {
		return f.PageMax
	}
	return 100
}

// syncFeed spends at most MaxPages on a scheduled head poll and catch-up.
// A one-page budget leaves continuation to the cycles between head polls.
func (s *Service) syncFeed(parent context.Context, f core.ReleaseFeed, scheduled bool) error {
	parent = store.WithSQLiteBackgroundWriter(parent)
	c, err := s.checkpoint(parent, f)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(parent, 90*time.Second)
	defer cancel()
	limit := min(20, max(1, s.budgets().MaxPages))
	if s.hasOnePage(ctx, f) {
		limit = 1
	}
	size := pageSize(f)
	var matches []feedMatch
	save := func(message string, complete bool) error {
		if c.target != "" && c.started == 0 {
			c.started = s.now().Unix()
		}
		return s.saveCheckpoint(parent, f, c, message, matches, complete)
	}
	finish := func() error {
		delete(s.feedRepeats, f.ID)
		c = feedCheckpoint{head: c.head, stored: c.stored}
		return save("Feed is current within the recent-release window", true)
	}
	giveUp := func() error {
		delete(s.feedRepeats, f.ID)
		var from time.Time
		if since := cmp.Or(c.synced, c.started); since != 0 {
			from = time.Unix(since, 0)
		}
		s.log.Info("gap in a release feed given up", "source", logredact.IndexerRef(f.ID), "open", c.open(s.now()).Round(time.Minute))
		if err := s.noteSkipped(parent, f, from); err != nil {
			return err
		}
		c = feedCheckpoint{head: c.head, stored: c.stored}
		if a := s.cfg().Availability; tells(f, core.TypeEpisode) && s.canSearchForEpisodes(a) || tells(f, core.TypeMovie) && s.canSearchForFilms(a) {
			return save(feedSearched, true)
		}
		return save(feedGaveUp, true)
	}
	// ended is for a feed that has nothing behind what it gave. Unless that reaches back
	// to what was there at the last look, something was missed.
	reached := false
	ended := func() error {
		if reached || c.target == "" || c.target == bootstrapTarget && c.bridge == "" {
			return finish()
		}
		if err := s.noteOnePage(parent, f, c); err != nil {
			return err
		}
		return giveUp()
	}
	over := c.over(s.now())
	initial := c.head == "" && c.target == ""
	if initial && s.cfg().Availability.CatchUp {
		c.target = bootstrapTarget
	}
	saved := c
	// A stable feed either advances its active cursor, completes, or records
	// the reason it cannot continue. A failed boundary check replaces the
	// stale cursor with a rescan starting from a page we actually covered.
	headPollDue := scheduled || limit > 1 || c.target == "" || over
	offset, expected := 0, ""
	var before []core.Release
	var headPage feedCursor
	resume := func(after int) {
		cursor := c.cursor()
		offset = max(after, cursor.resume(size))
		expected = ""
		if cursor.tail != "" && cursor.offset >= after {
			expected = cursor.tail
		}
	}
	if !headPollDue {
		resume(0)
	}
	policy := s.policy()
	for page := 0; page < limit; page++ {
		atHead := offset == 0 && expected == ""
		requestCtx := s.budgetContext(ctx, feedPage)
		if page == 0 && scheduled {
			requestCtx = s.budgetContext(ctx, headPoll)
		}
		requestCtx, coverage := core.WithSearchCoverage(requestCtx)
		requestCtx, private := core.WithPrivateHashes(requestCtx)
		releases, e := s.d.Feeds.Recent(requestCtx, f.ID, offset, size)
		// Before anything of the page is left out, and whatever becomes of it.
		if hashes := append(private.Hashes(), privateOf(releases)...); len(hashes) > 0 {
			note, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			noted := s.notePrivate(note, hashes)
			stop()
			e = cmp.Or(e, noted)
		}
		if e != nil {
			if parent.Err() == nil {
				_ = save(safeReason(e), false)
			}
			return e
		}
		if atHead && len(releases) < size && !f.SinglePage {
			// Recent may have loaded page limits after the descriptor was read.
			for _, source := range s.feedSources() {
				if source.ID == f.ID {
					size = min(size, pageSize(source))
					break
				}
			}
		}
		// Also what comes on a page that does not follow the one before.
		for i := range releases {
			readName(&releases[i])
		}
		eligible := feedCategories(f, releases)
		// Asked before the page is stored, which moves the time of what is on it.
		reaches := reached
		if last := cmp.Or(c.target, c.head); !reached && last != "" && feedIndex(releases, last) < 0 {
			if reaches, e = s.reachesBack(ctx, f, c, releases, len(releases) >= size); e != nil {
				return e
			}
		}
		if e = s.retainPage(ctx, f, eligible); e != nil {
			return e
		}
		incomplete := coverage.Incomplete()
		if !incomplete && expected != "" && feedIndex(releases, expected) < 0 && c.open(s.now()) >= feedRescan {
			expected = "" // a few may be missed; go on from here
		} else if !incomplete && expected != "" && feedIndex(releases, expected) < 0 {
			*c.cursor() = headPage
			if e = save(feedCatchingUp, false); e != nil {
				return e
			}
			c.stored = true
			saved = c
			matches = nil
			expected = ""
			offset = 0
			if headPage.tail != "" {
				offset = headPage.offset + 1
			}
			continue
		}
		if !incomplete && expected != "" && size == 1 {
			// A one-row page verifies the cursor by itself. Persist the next
			// offset even if this request used the last available page.
			offset++
			*c.cursor() = feedCursor{offset: offset}
			expected = ""
			continue
		}
		if !incomplete && len(releases) == 0 {
			if atHead && c.head != "" {
				// It had releases before: a failure that looks like an answer.
				_ = save(safeReason(errFeedEmptied), false)
				return errFeedEmptied
			}
			return ended()
		}

		if offset > 0 && size > 1 && s.sameAgain(f.ID, expected, before, releases) || offset > 0 && size > 1 &&
			(releases[0].ID == c.head || headPage.tail != "" && feedIndex(releases, c.head) >= 0) {
			// The newest release again, so many places further back, or the page before:
			// this indexer has no older ones, and what a gap has lost it can't give any more.
			if reached {
				return finish()
			}
			if e = s.noteOnePage(parent, f, c); e != nil {
				return e
			}
			return giveUp()
		}
		if offset > 0 && !f.SinglePage {
			if e = s.hasOlderPages(parent, f); e != nil {
				return e
			}
		}
		before = releases
		oldPage := true
		// A page entirely older than the previous sync can close a gap
		// whose target was deleted. Finish a pending historical walk first.
		pastGap := c.target != bootstrapTarget && c.synced > 0
		for i := range releases {
			r := &releases[i]
			if !r.PubDate.IsZero() && (c.oldest == 0 || r.PubDate.Unix() < c.oldest) {
				c.oldest = r.PubDate.Unix()
			}
			if r.PubDate.IsZero() || r.PubDate.After(s.now().Add(-time.Duration(max(60, s.cfg().Availability.EffectiveMovieEvidenceDays())+1)*24*time.Hour)) {
				oldPage = false
			}
			if r.PubDate.IsZero() || r.PubDate.After(time.Unix(c.synced, 0).Add(-24*time.Hour)) {
				pastGap = false
			}
		}
		reached = reaches
		if len(eligible) > 0 {
			matched, e := s.d.Catalog.ReleaseMatches(ctx, eligible)
			if e != nil {
				return e
			}
			var ids []string
			for i, r := range eligible {
				if len(matched[i]) > 0 {
					ids = append(ids, r.ID)
				}
			}
			stored, e := s.seenCopies(ctx, f.ID, ids)
			if e != nil {
				return e
			}
			for i, r := range eligible {
				for _, t := range matched[i] {
					if !s.sameCopy(stored, f, t, r) {
						if e = s.rememberNew(ctx, f, t, r, policy); e != nil {
							return e
						}
					}
					matches = append(matches, feedMatch{release: r.ID, title: t.Key})
				}
			}
		}
		if incomplete {
			// Retain useful rows and matches while keeping the last saved
			// boundaries. A partial response cannot verify or reset a cursor.
			return s.saveCheckpoint(parent, f, saved, safeReason(core.ErrSourceUnavailable), matches, false)
		}

		end := offset + len(releases)
		tail := feedCursor{tail: releases[len(releases)-1].ID, offset: end - 1}
		if atHead {
			headPage = tail
			previous := c.head
			c.head = releases[0].ID
			if over && feedIndex(releases, c.target) < 0 {
				return giveUp()
			}
			if previous != "" {
				switch i := feedIndex(releases, previous); {
				case i >= 0:
					if c.target == "" {
						return finish()
					}
					c.cursor().offset += i
				case c.target == "":
					c.target = previous
				case c.bridge == "" && c.feedCursor != (feedCursor{}):
					c.bridge = previous
				default:
					// Another burst arrived during the front walk. Read
					// through to the original bridge from this new head.
					*c.cursor() = feedCursor{}
				}
			}
		}
		if feedIndex(releases, c.target) >= 0 || oldPage || (offset > 0 && pastGap) || (initial && c.target == "") {
			return finish()
		}
		if len(releases) < size || s.hasOnePage(ctx, f) {
			return ended()
		}
		rejoined := false
		if i := feedIndex(releases, c.bridge); i >= 0 {
			c.offset += offset + i
			c.bridge, c.front = "", feedCursor{}
			rejoined = true
		}
		if (atHead || rejoined) && c.cursor().offset >= end {
			resume(end - 1)
			continue
		}
		*c.cursor() = tail
		offset, expected = end, ""
	}
	return save(feedCatchingUp, false)
}

// sameAgain reports that a feed has sent the page before for the second time in a row,
// although it was asked for an older one. Once can be a shift. tail is the last release
// of the page before where that one was read in an earlier round: the pages overlap by
// half then, so it stands in the middle of an older page and at the end of the same. More
// than 15 new releases between two rounds, twice in a row, make an older page of 50 look
// like the same one; a walk with one page a round hardly gets ahead then.
func (s *Service) sameAgain(feed, tail string, before, page []core.Release) bool {
	same := samePage(before, page)
	if tail != "" {
		same = feedIndex(page, tail) >= len(page)*4/5
	}
	if !same {
		delete(s.feedRepeats, feed)
		return false
	}
	if s.feedRepeats == nil {
		s.feedRepeats = map[string]int{}
	}
	if s.feedRepeats[feed]++; s.feedRepeats[feed] < 2 {
		return false
	}
	return true
}

// samePage reports a page with mostly the releases of the one before it, although it
// stands further back. New posts move only a few rows from one page to the next.
func samePage(before, page []core.Release) bool {
	ids := make(map[string]bool, len(before))
	for _, r := range before {
		ids[r.ID] = true
	}
	again := 0
	for _, r := range page {
		if ids[r.ID] {
			again++
		}
	}
	return again*2 > len(page)
}

func feedIndex(releases []core.Release, id string) int {
	if id != "" {
		for i, r := range releases {
			if r.ID == id {
				return i
			}
		}
	}
	return -1
}

// Pagination always counts the raw page, including excluded categories. A page
// full of non-video releases must not look like the end of the movie/TV feed.
func feedCategories(f core.ReleaseFeed, rs []core.Release) []core.Release {
	if len(f.Categories) == 0 {
		return rs
	}
	out := make([]core.Release, 0, len(rs))
	for _, r := range rs {
		allowed := r.Category == 0 // some otherwise-valid APIs omit category attributes
		for _, cat := range f.Categories {
			if r.Category == cat || (cat%1000 == 0 && r.Category/1000 == cat/1000) {
				allowed = true
			}
		}
		if allowed {
			out = append(out, r)
		}
	}
	return out
}
