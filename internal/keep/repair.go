package keep

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A lost copy is put back by a job of its own kind (JobPutBack): the same
// torrent again, on the account that lost it and on no other, without a search.
// The leader's turn (RepairTorrent) takes the losses that are due, those of a
// torrent on an account together, and lets one title lead: once the torrent is
// there the others have their files again. What follows for a row is decided by
// next alone, from facts read in one transaction. Every row that is looked at
// ends, waits for work under way, gets a later time or its turn, so nothing is
// looked at twice for the same thing and an interrupted turn leaves nothing to
// undo.

const (
	// repairsAtOnce is how many torrents are repaired for one account in
	// repairsWithin.
	repairsAtOnce = 10
	repairsWithin = 6 * time.Hour
	// lossRest is when a loss is looked at again that nothing can be done for.
	lossRest = 24 * time.Hour
	// unprovenSends is how often a torrent is sent, without having been there in
	// between, to an account that cannot prove what it does not have.
	unprovenSends = 2
)

// RepairEnv is what a server knows of the accounts and the titles that the
// stored rows do not say. What is nil forbids nothing.
type RepairEnv struct {
	TakesAdds func(provider string) bool // the account takes Keep's adds now
	// Proves reports whether the list of a provider proves that it does not have
	// an item (debrid.KeepProvesAbsence).
	Proves func(provider string) bool
	// Bars reports whether a block or a strict pin keeps the release from the
	// title.
	Bars func(core.RatingKey, core.Release) bool
}

// SetRepairs is called once, before the store is used.
func (s *Store) SetRepairs(env RepairEnv) { s.changes.repairs = env }

// repairHeld is the outcome of a repair whose account has the torrent under an item
// that Keep may not use, until a time: an edit of the accounts changes nothing there.
const repairHeld = "held"

// repairRecord is a row of keep_repairs. outcome is what the losses rest for
// until then.
type repairRecord struct {
	sends          int
	started, until time.Time
	outcome        string
}

// lossFacts is what is known of one title and its open loss.
type lossFacts struct {
	bar     string // why none may be put back (repairBars); lossBack and lossReplaced end it
	working bool   // a job is in the way, or the torrent is being put back
	addOpen bool
	times   int // which loss of the title this is
	record  repairRecord
	proves  bool      // the account can prove that it does not have an item
	free    time.Time // when the account has a repair left
	room    time.Time // until when the account is full (keep_account_full)
	unfit   bool      // the torrent had nothing for this title
}

// lossNext is what follows for an open loss: it ends, waits for work under way,
// has its turn when the account has one left, rests until a time, or, with none
// of these, can be repaired now.
type lossNext struct {
	end, wait, turn bool
	until           time.Time
	why             string
}

// next is the one rule for that.
func (f lossFacts) next(now time.Time) lossNext {
	rest := func(why string) lossNext { return lossNext{until: now.Add(lossRest), why: why} }
	daily := f.record.started.Add(lossRest)
	switch {
	case f.bar == lossBack || f.bar == lossReplaced:
		return lossNext{end: true, why: f.bar}
	case f.working:
		return lossNext{wait: true}
	case f.bar != "":
		return rest(f.bar)
	case f.addOpen:
		return lossNext{until: now.Add(time.Hour), why: lossAddOpen}
	case f.record.sends >= unprovenSends && !f.proves:
		return rest(lossSent)
	case f.record.until.After(now) && f.unfit:
		return lossNext{until: f.record.until, why: lossUnfit}
	case f.record.until.After(now) && f.record.outcome == repairHeld:
		return lossNext{until: f.record.until, why: lossWait}
	case f.record.until.After(now):
		return lossNext{until: f.record.until, why: f.record.outcome}
	case f.room.After(now):
		return lossNext{until: f.room, why: lossWait}
	case f.times >= RepeatedLosses && !f.record.started.IsZero() && daily.After(now):
		return lossNext{until: daily, why: lossDaily}
	case f.free.After(now):
		return lossNext{turn: true, why: lossAllowance}
	}
	return lossNext{}
}

// repairPlaces are when each account that has begun its repairs for now has one
// left again. starts are when its torrents were begun last; one that lies in the
// future counts as now.
func repairPlaces(starts map[string][]time.Time, now time.Time) map[string]time.Time {
	out := map[string]time.Time{}
	for account, at := range starts {
		if len(at) < repairsAtOnce {
			continue
		}
		at = slices.Clone(at)
		for i, t := range at {
			if t.After(now) {
				at[i] = now
			}
		}
		slices.SortFunc(at, time.Time.Compare)
		if free := at[len(at)-repairsAtOnce].Add(repairsWithin); free.After(now) {
			out[account] = free
		}
	}
	return out
}

// lossLead is a title that can lead the repair of its torrent.
type lossLead struct {
	keep   int64
	unfit  bool // the torrent had nothing for it the last time
	exact  bool // a pick by hand or a strict pin: it takes no other release later
	listed bool // a person keeps it
	at     int64
	id     int64 // of its loss
}

// leads orders the titles of a torrent by who leads its repair: one that it can
// have something for, an ordinary one before one that has only this release, a
// person's before a show's, then the loss that was there first.
func (a lossLead) leads(b lossLead) int {
	last := func(a, b bool) int { return cmp.Compare(store.BoolInt(a), store.BoolInt(b)) }
	return cmp.Or(last(a.unfit, b.unfit), last(a.exact, b.exact), last(!a.listed, !b.listed),
		last(a.at == 0, b.at == 0), cmp.Compare(a.at, b.at), cmp.Compare(a.id, b.id))
}

// Repairs returns the release that the job puts back and the account that lost
// it, by the record the job was made with, if it is one that does.
func (j Job) Repairs() (Pick, bool) {
	if j.Kind != JobPutBack {
		return Pick{}, false
	}
	p, ok := ParsePick(j.ResumeRelease)
	return p, ok && p.Content != "" && p.By != "" && p.Account != ""
}

// repairFailed reports that the job ended without the copy it was to put back
// (repairEnded).
func (j Job) repairFailed() bool {
	_, repairs := j.Repairs()
	return repairs && j.Status == JobFailed
}

// yields reports a job nobody pressed for that a person's takes the place of.
func (j Job) yields() bool {
	_, repairs := j.Repairs()
	return repairs || j.Kind == JobSeason
}

// restAfter is until when a repair that ended with last keeps the next one off,
// and what the losses rest for. A time that an account named counts as it is,
// anything else is a day.
func restAfter(last Attempt, now time.Time) (until time.Time, why string) {
	day := now.Add(lossRest)
	switch what, at := EndOf(last, "", now); what {
	case EndEpisode:
		return day, lossDaily
	case EndAccount:
		if last.Outcome == attemptHeld && at.After(now) {
			return at, repairHeld
		}
		if at.After(now) {
			return at, lossWait
		}
	}
	return day, lossGivenUp
}

// lockRepaired locks the loss that repairEnded writes, for a transaction that has the
// leadership before it writes how the job ended (locks.go).
func (s *Store) lockRepaired(ctx context.Context, j Job) error {
	if !j.repairFailed() {
		return nil
	}
	if ok, err := s.lossesKnown(ctx); err != nil || !ok {
		return err
	}
	_, err := s.lockIDs(ctx, `SELECT id FROM keep_losses WHERE ended IS NULL AND keep_id=?`, j.KeepID)
	return err
}

// repairEnded writes down how the repair j failed, in the transaction that ends
// it. If the torrent has nothing for its title, that title leads after the others.
func (s *Store) repairEnded(ctx context.Context, j Job) error {
	if ok, err := s.lossesKnown(ctx); err != nil || !ok || j.Status != JobFailed {
		return err
	}
	open, err := s.openLosses(ctx, `keep_id=?`, j.KeepID)
	if err != nil {
		return err
	}
	p, ok := j.Repairs()
	unfit := int64(0)
	if len(open) == 1 {
		h, err := s.Hold(ctx, open[0].hold)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if !ok { // its record cannot be read: it was for what the title has lost
			p = Pick{Content: h.ContentKey, Account: open[0].account, Name: h.Name, Size: h.Size}
		}
		if h.ContentKey == p.Content && open[0].account == p.Account {
			unfit = open[0].id
		}
	}
	if p.Content == "" {
		return nil
	}
	if ok && p.End == EndNoRoom {
		if err := s.lockLeader(ctx); err != nil {
			return err
		}
		return s.notBegun(ctx, p)
	}
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return err
	}
	last, _ := j.LastAttempt()
	if what, _ := EndOf(last, "", now); what == EndEpisode && unfit != 0 {
		if _, err := s.db.ExecContext(ctx, `UPDATE keep_losses SET why=? WHERE id=? AND ended IS NULL`, lossUnfit, unfit); err != nil {
			return err
		}
		if err := s.refreshNeeds(ctx, oneBinding, j.KeepID, j.TitleKey); err != nil {
			return err
		}
		s.touchKeep(j.KeepID)
	}
	if err := s.lockLeader(ctx); err != nil {
		return err
	}
	return s.torrentRests(ctx, j.TitleKey, p, last, now)
}

// torrentRests writes down until when the torrent of p is not tried again on its
// account, and why, by how the last try ended. The caller holds the leadership.
func (s *Store) torrentRests(ctx context.Context, title core.RatingKey, p Pick, last Attempt, now time.Time) error {
	if ok, err := s.lossesKnown(ctx); err != nil || !ok {
		return err
	}
	was, err := s.repairRecord(ctx, p.Content, p.Account)
	if err != nil {
		return err
	}
	until, why := restAfter(last, now)
	n, err := changedRows(s.db.ExecContext(ctx, `UPDATE keep_repairs SET until=?,outcome=? WHERE content_key=? AND account_fp=?`, ms(until), why, p.Content, p.Account))
	if err != nil || n == 0 || was.outcome == why {
		return err
	}
	return s.record(ctx, now, HistoryEvent{Title: title, Event: EventRepairEnded, Result: last.Outcome, Name: p.Name, Size: p.Size})
}

// lockLeader takes the leadership, as a transaction does that then writes
// keep_repairs (locks.go).
func (s *Store) lockLeader(ctx context.Context) error {
	tx, ok := s.db.(*sql.Tx)
	if !ok {
		return nil
	}
	return checkLeader(ctx, tx, s.pool, s.leader, s.epoch)
}

func (s *Store) repairRecord(ctx context.Context, content, account string) (r repairRecord, err error) {
	var started, until int64
	err = s.db.QueryRowContext(ctx, `SELECT sends,started,until,outcome FROM keep_repairs WHERE content_key=? AND account_fp=?`, content, account).Scan(&r.sends, &started, &until, &r.outcome)
	if errors.Is(err, sql.ErrNoRows) {
		return r, nil
	}
	r.started, r.until = fromMS(started), fromMS(until)
	return r, err
}

// purposeRestore is the purpose of the add of a repair, and of no other add
// (Dispatch.Purpose).
const purposeRestore = "restore"

// repairSent counts a send of a repair, when it is authorized (1) and when it is
// proven that nothing left (-1). ErrStale without a record to count it in: then
// it may not be sent. The caller holds the leadership.
func (s *Store) repairSent(ctx context.Context, content, account string, n int) error {
	err := changed(s.db.ExecContext(ctx, `UPDATE keep_repairs SET sends=sends+? WHERE content_key=? AND account_fp=? AND sends+?>=0`, n, content, account, n))
	if n < 0 && errors.Is(err, ErrStale) {
		return nil
	}
	return err
}

// notBegun gives back the place and the day of a repair that its account had no
// room for, and has the torrent rest until there is some. That started is 0 beside a
// time says that it is for this (repairsHaveRoom). The caller holds the leadership.
func (s *Store) notBegun(ctx context.Context, p Pick) error {
	_, err := s.db.ExecContext(ctx, `UPDATE keep_repairs SET started=0,until=?,outcome=? WHERE content_key=? AND account_fp=?`, p.EndUntil, lossWait, p.Content, p.Account)
	return err
}

// repairsHaveRoom ends that torrents rest because their account could take nothing
// (lossWait): those of one that has room now, which were not begun, or after an edit of
// the accounts all, also those whose try was in vain. When their losses are looked at is
// another matter (changeLosses). The caller holds the leadership.
func (s *Store) repairsHaveRoom(ctx context.Context, where string, args ...any) error {
	if ok, err := s.lossesKnown(ctx); err != nil || !ok {
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE keep_repairs SET until=0 WHERE until>0 AND outcome='`+lossWait+`' AND `+where, args...)
	return err
}

// startable says of titles why nothing is begun for them that nobody pressed
// for: nothing may be done for them (unwanted), or only a show keeps them that
// does nothing by itself. The others are not in it.
func (s *Store) startable(ctx context.Context, ids []int64) (map[int64]string, error) {
	out := map[int64]string{}
	not, err := s.unwanted(ctx, ids)
	if err != nil {
		return nil, err
	}
	for part := range slices.Chunk(ids, 256) {
		// Kept by nobody's press and by no show.
		gone, err := s.readIDs(ctx, `SELECT id FROM keep_titles WHERE id IN (`+marks(len(part))+`) AND NOT `+listedSQL("keep_titles.id")+` AND NOT EXISTS(SELECT 1 FROM keep_reasons WHERE keep_id=keep_titles.id AND reason='monitor')`, anys(part)...)
		if err != nil {
			return nil, err
		}
		not = append(not, gone...)
	}
	for _, id := range not {
		out[id] = lossNotWanted
	}
	shows := map[int64][]int64{}
	for part := range slices.Chunk(ids, 256) {
		if err := s.each(ctx, `SELECT r.keep_id,r.source FROM keep_reasons r WHERE r.keep_id IN (`+marks(len(part))+`) AND `+showOnlySQL, func(rows *sql.Rows) error {
			var id int64
			var source string
			err := rows.Scan(&id, &source)
			if show := ShowOf([]Reason{{ReasonMonitor, source}}); out[id] != lossNotWanted {
				shows[show] = append(shows[show], id)
				out[id] = lossAutoOff // until one of its shows does
			}
			return err
		}, anys(part)...); err != nil {
			return nil, err
		}
	}
	for show, ids := range shows {
		sh, err := s.readShow(ctx, show)
		if err != nil {
			return nil, err
		}
		for part := range slices.Chunk(ids, 256) {
			fills, err := s.filledBy(ctx, sh, part)
			if err != nil {
				return nil, err
			}
			for _, id := range fills {
				delete(out, id)
			}
		}
	}
	return out, nil
}

// lostTitle is a kept title with an open loss.
type lostTitle struct {
	Binding
	loss           openLoss
	pinned, listed bool
	provider       string // of the account it was lost on, while that is in use
	// bar is why its copy may not be put back now by itself, "" if it may.
	bar string
}

// release is what would be put back for it.
func (t lostTitle) release(h Hold) core.Release {
	return core.Release{ID: cmp.Or(t.ReleaseID, h.ReleaseID, h.ContentKey), Protocol: core.ProtocolTorrent, InfoHash: strings.ToLower(h.ContentKey), Name: h.Name, Size: h.Size}
}

// lostTitles are those of keeps that have an open loss, and the one answer to
// whether a lost copy may be put back: its loss is open and of a copy that was
// there, the account that lost it is in use, believed and takes adds, and the
// title is right, wanted and may have it by itself. The turn asks it, the claim
// of the job does, and the transaction that authorizes the send.
func (s *Store) lostTitles(ctx context.Context, keeps []int64) (map[int64]*lostTitle, error) {
	out := map[int64]*lostTitle{}
	if ok, err := s.lossesKnown(ctx); err != nil || !ok || len(keeps) == 0 {
		return out, err
	}
	in, args := ` IN (`+marks(len(keeps))+`)`, anys(keeps)
	open, err := s.openLosses(ctx, `keep_id`+in, args...)
	if err != nil {
		return nil, err
	}
	for _, l := range open {
		out[l.keep] = &lostTitle{loss: l}
	}
	bindings, err := s.bindings(ctx, bindingQuery+` WHERE b.keep_id`+in, args...)
	if err != nil {
		return nil, err
	}
	for _, b := range bindings {
		if t := out[b.KeepID]; t != nil {
			t.Binding = b
		}
	}
	marked, picked := map[int64]bool{}, map[int64]bool{}
	for _, q := range []struct {
		query string
		on    func(*lostTitle)
	}{
		{`SELECT b.keep_id FROM keep_bindings b JOIN resolver_pins p ON p.rating_key=b.title_key AND p.fallback=0 WHERE b.keep_id` + in, func(t *lostTitle) { t.pinned = true }},
		{`SELECT id FROM keep_titles WHERE ` + listedSQL("keep_titles.id") + ` AND id` + in, func(t *lostTitle) { t.listed = true }},
		{`SELECT b.keep_id FROM keep_bindings b WHERE ` + currentRenumbered + ` AND b.keep_id` + in, func(t *lostTitle) { marked[t.loss.keep] = true }},
	} {
		ids, err := s.readIDs(ctx, q.query, args...)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			if t := out[id]; t != nil {
				q.on(t)
			}
		}
	}
	latest, err := s.jobs(ctx, latestJobsSQL(store.DialectOf(s.pool), jobColumns, ` WHERE b.keep_id`+in), args...)
	if err != nil {
		return nil, err
	}
	for i, j := range latest {
		if t := out[j.KeepID]; t != nil {
			picked[j.KeepID] = pickSummary(&latest[i], t.Revision) != nil
		}
	}
	frozen, err := s.frozenNow(ctx)
	if err != nil {
		return nil, err
	}
	barred, err := s.startable(ctx, keeps)
	if err != nil {
		return nil, err
	}
	routes, err := s.lossRoutes(ctx, s.holdsOf(out))
	if err != nil {
		return nil, err
	}
	holds := map[int64]Hold{}
	env := s.changes.repairs
	for id, t := range out {
		takes := false
		for _, r := range routes[t.loss.hold] {
			if r.account == t.loss.account && r.used && (t.provider == "" || !takes) {
				t.provider, takes = r.provider, env.TakesAdds == nil || env.TakesAdds(r.provider)
			}
		}
		has, _, _ := lossOf(t.FilePath, routes[t.loss.hold])
		switch {
		case t.HoldID != t.loss.hold && t.loss.why != lossBack:
			t.bar = lossReplaced
		case t.loss.why == lossBack || has:
			t.bar = lossBack
		case t.loss.cause != lossGone:
			t.bar = lossFailedCopy
		case t.provider == "":
			t.bar = lossNoAccount
		case frozen[t.loss.account]:
			t.bar = lossFrozen
		case marked[id]:
			t.bar = lossRenumbered
		case picked[id]:
			t.bar = lossPick
		case barred[id] != "":
			t.bar = barred[id]
		case !takes:
			t.bar = lossAddsOff
		case env.Bars != nil:
			h, ok := holds[t.HoldID]
			if !ok {
				if h, err = s.Hold(ctx, t.HoldID); err != nil {
					return nil, err
				}
				holds[t.HoldID] = h
			}
			if env.Bars(t.TitleKey, t.release(h)) {
				t.bar = lossBlocked
			}
		}
	}
	return out, nil
}

func (s *Store) holdsOf(titles map[int64]*lostTitle) []int64 {
	holds := map[int64]bool{}
	for _, t := range titles {
		holds[t.loss.hold] = true
	}
	return slices.Sorted(maps.Keys(holds))
}

// repairMay reports whether the repair j may still send: what its title has lost
// is the torrent its record names, on the account it names.
func (s *Store) repairMay(ctx context.Context, j Job) (bool, error) {
	p, _ := j.Repairs()
	titles, err := s.lostTitles(ctx, []int64{j.KeepID})
	t := titles[j.KeepID]
	if err != nil || t == nil || t.bar != "" || t.loss.account != p.Account {
		return false, err
	}
	h, err := s.Hold(ctx, t.loss.hold)
	return err == nil && h.ContentKey == p.Content, err
}

// RepairClaimed is whether job j, which is about to be claimed, may run. One that
// has its add open (adding) does in any case: what was sent is seen through.
func (s *Store) RepairClaimed(ctx context.Context, j Job, adding bool) (bool, error) {
	if _, ok := j.Repairs(); !ok || adding {
		return true, nil
	}
	return s.repairMay(ctx, j)
}

// LostItem is the item on an account that had the file a title has lost there, the
// one that went last of several; "" if none is recorded.
func (s *Store) LostItem(ctx context.Context, keep int64, account string) (item string, err error) {
	if ok, err := s.lossesKnown(ctx); err != nil || !ok {
		return "", err
	}
	return item, s.each(ctx, `SELECT r.item_id,r.selection,b.file_path FROM keep_losses l JOIN keep_bindings b ON b.keep_id=l.keep_id
 JOIN keep_routes r ON r.hold_id=l.hold_id AND r.account_fp=l.account_fp AND r.status='gone' AND r.item_id<>''
 WHERE l.keep_id=? AND l.account_fp=? AND l.ended IS NULL ORDER BY r.gone_at DESC,r.item_id`, func(rows *sql.Rows) error {
		var id, raw, file string
		var selection Selection
		if err := rows.Scan(&id, &raw, &file); err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(raw), &selection); err != nil {
			return err
		}
		if item == "" && selection.Covers(file) {
			item = id
		}
		return nil
	}, keep, account)
}

// LostFiles are the files of a torrent that titles but keep are bound to and have
// lost.
func (s *Store) LostFiles(ctx context.Context, content string, keep int64) (out []BoundFile, err error) {
	if ok, err := s.lossesKnown(ctx); err != nil || !ok {
		return nil, err
	}
	return out, s.each(ctx, `SELECT b.file_path,b.file_size FROM keep_holds h JOIN keep_losses l ON l.hold_id=h.id AND l.ended IS NULL JOIN keep_bindings b ON b.keep_id=l.keep_id AND b.hold_id=h.id
 WHERE h.protocol=? AND h.content_key=? AND l.keep_id<>? AND b.file_size>0 ORDER BY b.keep_id`, func(rows *sql.Rows) error {
		var f BoundFile
		err := rows.Scan(&f.Path, &f.Size)
		out = append(out, f)
		return err
	}, core.ProtocolTorrent, content, keep)
}

const (
	activeStatus = `('queued','running','waiting')`
	lossSort     = `SELECT l.id,l.hold_id,l.account_fp,l.at,COALESCE(p.started,0) AS started FROM keep_losses l LEFT JOIN keep_holds h ON h.id=l.hold_id LEFT JOIN keep_repairs p ON p.content_key=h.content_key AND p.account_fp=l.account_fp WHERE l.ended IS NULL AND `
	// waitedSQL selects the losses that waited for work and have none any more,
	// however it ended.
	waitedSQL = `l.due IS NULL
 AND NOT EXISTS(SELECT 1 FROM keep_jobs j WHERE j.keep_id=l.keep_id AND j.status IN ` + activeStatus + `)
 AND NOT EXISTS(SELECT 1 FROM keep_losses o JOIN keep_jobs j ON j.keep_id=o.keep_id AND j.status IN ` + activeStatus + ` AND j.kind='put-back' WHERE o.hold_id=l.hold_id AND o.account_fp=l.account_fp AND o.ended IS NULL)`
	// One that waits for its turn is not looked at while its account has none,
	// unless its torrent has had one already.
	dueLossesSQL    = `l.due<=? AND (l.why<>'` + lossAllowance + `' OR p.started>?`
	repairsBegunSQL = `SELECT account_fp,started FROM keep_repairs WHERE started>? AND account_fp IN (SELECT account_fp FROM keep_losses WHERE ended IS NULL)`
)

// LostTorrent is a torrent that was lost on an account.
type LostTorrent struct {
	Hold    int64
	Account string
}

// places are when the accounts that have had their repairs for now have one left.
func (s *Store) places(ctx context.Context, now time.Time) (map[string]time.Time, error) {
	starts := map[string][]time.Time{}
	err := s.each(ctx, repairsBegunSQL, func(rows *sql.Rows) error {
		var fp string
		var at int64
		err := rows.Scan(&fp, &at)
		starts[fp] = append(starts[fp], fromMS(at))
		return err
	}, ms(now.Add(-repairsWithin)))
	return repairPlaces(starts, now), err
}

// dueLosses is the condition for the losses that are to be looked at now.
func dueLosses(places map[string]time.Time, now time.Time) (string, []any) {
	full := slices.Sorted(maps.Keys(places))
	args := []any{ms(now), ms(now.Add(-repairsWithin))}
	if len(full) == 0 {
		return dueLossesSQL + ` OR 1=1)`, args
	}
	for _, fp := range full {
		args = append(args, fp)
	}
	return dueLossesSQL + ` OR l.account_fp NOT IN (` + marks(len(full)) + `))`, args
}

// DueLosses are up to n torrents with a loss to look at: those never tried first,
// then the one whose last try is longest ago, then by when they were lost, those
// from before losses were written down last.
func (s *Store) DueLosses(ctx context.Context, n int) (out []LostTorrent, err error) {
	if ok, err := s.lossesKnown(ctx); err != nil || !ok {
		return nil, err
	}
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return nil, err
	}
	places, err := s.places(ctx, now)
	if err != nil {
		return nil, err
	}
	due, args := dueLosses(places, now)
	return out, s.each(ctx, `SELECT hold_id,account_fp FROM (`+lossSort+due+` UNION ALL `+lossSort+waitedSQL+`) d GROUP BY hold_id,account_fp ORDER BY MIN(started),MIN(CASE WHEN at=0 THEN `+maxID+` ELSE at END),MIN(id)`+limit(n), func(rows *sql.Rows) error {
		var l LostTorrent
		err := rows.Scan(&l.Hold, &l.Account)
		out = append(out, l)
		return err
	}, args...)
}

// NextLoss is when a loss is to be looked at next; zero for never.
func (s *Store) NextLoss(ctx context.Context) (time.Time, error) {
	if ok, err := s.lossesKnown(ctx); err != nil || !ok {
		return time.Time{}, err
	}
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return time.Time{}, err
	}
	places, err := s.places(ctx, now)
	if err != nil {
		return time.Time{}, err
	}
	if due, err := s.DueLosses(ctx, 1); err != nil || len(due) > 0 {
		return now, err
	}
	var first time.Time
	at := func(t time.Time) {
		if first.IsZero() || t.Before(first) {
			first = t
		}
	}
	var next sql.NullInt64
	if err := s.db.QueryRowContext(ctx, `SELECT MIN(due) FROM keep_losses WHERE ended IS NULL AND due>?`, ms(now)).Scan(&next); err != nil {
		return time.Time{}, err
	}
	if next.Valid {
		at(fromMS(next.Int64))
	}
	for fp, free := range places {
		var waits bool
		if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_losses WHERE ended IS NULL AND due<=? AND account_fp=?)`, ms(now), fp).Scan(&waits); err != nil {
			return time.Time{}, err
		}
		if waits {
			at(free)
		}
	}
	return first, nil
}

const (
	lossPageEnd = `SELECT keep_id FROM keep_bindings WHERE keep_id>? ORDER BY keep_id LIMIT 1 OFFSET ?`
	lossPageSQL = `SELECT DISTINCT b.hold_id FROM keep_bindings b JOIN keep_routes r ON r.hold_id=b.hold_id WHERE b.keep_id>? AND b.keep_id<=? AND r.status IN ('gone','failed')`
	lossPage    = 1000
)

// FindLosses is one step of the walk over what is kept, after a keep, for copies
// that were lost without a row: before this server wrote losses down, or while
// one led that does not. They have no time and count for no repeated loss. It
// returns the keep to go on after, and more false at the end.
func (s *Store) FindLosses(ctx context.Context, after int64) (next int64, more bool, err error) {
	if ok, err := s.lossesKnown(ctx); err != nil || !ok {
		return after, false, err
	}
	switch err := s.db.QueryRowContext(ctx, lossPageEnd, after, lossPage-1).Scan(&next); {
	case errors.Is(err, sql.ErrNoRows):
		next = 1<<63 - 1
	case err != nil:
		return after, false, err
	default:
		more = true
	}
	holds, err := s.readIDs(ctx, lossPageSQL, after, next)
	if err != nil || len(holds) == 0 {
		return next, more, err
	}
	slices.Sort(holds)
	if _, err := s.fenced(ctx, func(st *Store) (int64, error) {
		if err := st.lockHolds(ctx, holds...); err != nil {
			return 0, err
		}
		return 0, st.changeLosses(ctx, lossChange{holds: holds})
	}); err != nil {
		return after, false, err
	}
	return next, more, nil
}

// RepairStep is the version of Keep's schema a server has to know before a lost
// copy is put back.
const RepairStep = lossStep

// RepairGround is what the losses rest on that no transaction tells of: which
// accounts are in use and take adds, and which of them are frozen. When it
// changes, the losses that waited for that are due (RepairGroundChanged), and the
// walk for those without a row starts again.
func (s *Store) RepairGround(ctx context.Context) (string, error) {
	if ok, err := s.lossesKnown(ctx); err != nil || !ok {
		return "", err
	}
	var out []string
	a, ok := s.listAccounts()
	if ok {
		now, err := s.accountsNow(ctx, Evidence{Configured: a.Configured}, "")
		if err != nil {
			return "", err
		}
		for _, provider := range slices.Sorted(maps.Keys(now)) {
			takes := s.changes.repairs.TakesAdds == nil || s.changes.repairs.TakesAdds(provider)
			out = append(out, fmt.Sprintf("%q %q %t", provider, now[provider], takes))
		}
	}
	frozen, err := s.frozenNow(ctx)
	for _, fp := range slices.Sorted(maps.Keys(frozen)) {
		out = append(out, fmt.Sprintf("frozen %q", fp))
	}
	return strings.Join(out, "\n"), err
}

// RepairGroundChanged makes the losses due that rest because of an account, or
// because of an older server.
func (s *Store) RepairGroundChanged(ctx context.Context) error {
	_, err := s.fenced(ctx, func(st *Store) (int64, error) {
		return 0, st.changeLosses(ctx, lossChange{where: `why IN (?,?,?,?)`, args: []any{lossNoAccount, lossAddsOff, lossOlder, lossFrozen}})
	})
	return err
}

// HoldLosses has every loss that is due say that an older server keeps it from
// being put back. It is looked at again when that is gone (RepairGroundChanged).
func (s *Store) HoldLosses(ctx context.Context) error {
	if ok, err := s.lossesKnown(ctx); err != nil || !ok {
		return err
	}
	_, err := s.fenced(ctx, func(st *Store) (int64, error) {
		now, err := st.DatabaseTime(ctx)
		if err != nil {
			return 0, err
		}
		const due = `ended IS NULL AND due<=? AND why NOT IN ('back','older-server')`
		ids, err := st.lockIDs(ctx, `SELECT id FROM keep_losses WHERE `+due, ms(now))
		if err != nil {
			return 0, err
		}
		for part := range slices.Chunk(ids, 256) {
			in := `id IN (` + marks(len(part)) + `)`
			keeps, err := st.readIDs(ctx, `SELECT keep_id FROM keep_losses WHERE `+in, anys(part)...)
			if err != nil {
				return 0, err
			}
			if _, err := st.db.ExecContext(ctx, `UPDATE keep_losses SET due=?,why=? WHERE `+in, append([]any{ms(now.Add(lossRest)), lossOlder}, anys(part)...)...); err != nil {
				return 0, err
			}
			for _, id := range keeps {
				st.touchKeep(id)
			}
		}
		return int64(len(ids)), nil
	})
	return err
}

// RepairTorrent looks at the open losses of a torrent on an account and writes
// what follows for each. It reports whether it began a repair.
func (s *Store) RepairTorrent(ctx context.Context, lost LostTorrent) (begun bool, err error) {
	err = s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
		begun, err = s.WithTx(tx).repairTorrent(ctx, lost)
		return err
	})
	return begun && err == nil, err
}

const openLossesSQL = `hold_id=? AND account_fp=?`

func (s *Store) repairTorrent(ctx context.Context, lost LostTorrent) (bool, error) {
	rows, err := s.openLosses(ctx, openLossesSQL, lost.Hold, lost.Account)
	if err != nil || len(rows) == 0 {
		return false, err
	}
	var keeps []int64
	for _, l := range rows {
		keeps = append(keeps, l.keep)
	}
	slices.Sort(keeps)
	in, args := ` IN (`+marks(len(keeps))+`)`, anys(keeps)
	// While the titles are locked none of them gets a job, and while the hold is,
	// no reading changes what its copies say (locks.go).
	if err := s.lockKeeps(ctx, keeps); err != nil {
		return false, err
	}
	jobs, err := s.lockIDs(ctx, `SELECT id FROM keep_jobs WHERE status IN `+activeStatus+` AND keep_id`+in, args...)
	if err != nil {
		return false, err
	}
	if _, err := s.lockIDs(ctx, `SELECT keep_id AS id FROM keep_bindings WHERE keep_id`+in, args...); err != nil {
		return false, err
	}
	if err := s.lockHolds(ctx, lost.Hold); err != nil {
		return false, err
	}
	if _, err := s.lockIDs(ctx, `SELECT id FROM keep_losses WHERE ended IS NULL AND `+openLossesSQL, lost.Hold, lost.Account); err != nil {
		return false, err
	}
	if err := s.lockLeader(ctx); err != nil {
		return false, err
	}
	titles, err := s.lostTitles(ctx, keeps)
	if err != nil {
		return false, err
	}
	maps.DeleteFunc(titles, func(_ int64, t *lostTitle) bool { return t.loss.hold != lost.Hold || t.loss.account != lost.Account }) // changed meanwhile: it is due
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return false, err
	}
	h, err := s.Hold(ctx, lost.Hold)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return false, err
	}
	record, err := s.repairRecord(ctx, h.ContentKey, lost.Account)
	if err != nil {
		return false, err
	}
	places, err := s.places(ctx, now)
	if err != nil {
		return false, err
	}
	accounts, _ := s.listAccounts()
	full, err := s.FullAccounts(ctx, slices.Collect(maps.Values(accounts.Configured)), now)
	if err != nil {
		return false, err
	}
	free := places[lost.Account]
	if record.started.After(now.Add(-repairsWithin)) {
		free = time.Time{} // it has its place
	}
	working, puttingBack := map[int64]bool{}, false
	for part := range slices.Chunk(jobs, 256) {
		active, err := s.jobs(ctx, `SELECT `+jobColumns+` FROM keep_jobs WHERE id IN (`+marks(len(part))+`)`, anys(part)...)
		if err != nil {
			return false, err
		}
		for _, j := range active {
			working[j.KeepID] = true
			puttingBack = puttingBack || j.Kind == JobPutBack && titles[j.KeepID] != nil
		}
	}
	// An add of the torrent there that outlived its title counts for all: what
	// becomes of it is not known yet.
	var adding bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_dispatches WHERE content_key=? AND account_fp=?)`, h.ContentKey, lost.Account).Scan(&adding); err != nil {
		return false, err
	}
	open := map[int64]bool{}
	adds, err := s.readIDs(ctx, `SELECT DISTINCT keep_id FROM keep_dispatches WHERE keep_id`+in, args...)
	if err != nil {
		return false, err
	}
	for _, id := range adds {
		open[id] = true
	}
	next := map[int64]lossNext{}
	var ready []lossLead
	for _, id := range slices.Sorted(maps.Keys(titles)) {
		t := titles[id]
		f := lossFacts{bar: t.bar, working: working[id] || puttingBack, addOpen: adding || open[id], times: t.loss.times, record: record, free: free, room: full[accounts.Configured[t.provider]], unfit: t.loss.why == lossUnfit,
			proves: s.changes.repairs.Proves == nil || s.changes.repairs.Proves(t.provider)}
		next[id] = f.next(now)
		if next[id] == (lossNext{}) {
			ready = append(ready, lossLead{keep: id, unfit: f.unfit, exact: t.pinned || t.BoundBy == BoundByPick, listed: t.listed, at: t.loss.at, id: t.loss.id})
		}
	}
	lead, repair := int64(0), Pick{}
	if len(ready) > 0 {
		lead = slices.MinFunc(ready, lossLead.leads).keep
		if repair, err = s.lostPick(ctx, *titles[lead], h); err != nil {
			return false, err
		}
		if _, ok := (Job{Kind: JobPutBack, ResumeRelease: repair.Encode()}).Repairs(); !ok { // its record names no torrent that could be sent
			for id, n := range next {
				if n == (lossNext{}) {
					next[id] = lossNext{until: now.Add(lossRest), why: lossGivenUp}
				}
			}
			lead = 0
		}
	}
	var changed []int64
	for _, id := range slices.Sorted(maps.Keys(next)) {
		n, l := next[id], titles[id].loss
		var due, ended any
		switch {
		case n.end:
			ended = ms(now)
		case n.turn:
			due = 0
		case !n.until.IsZero():
			due = max(ms(n.until), ms(now)+1)
		default:
			n.why = l.why // what it said goes on while it is tried
		}
		if n.end || n.why != l.why || (due == nil) != (l.due == -1) { // what it shows can be another now
			changed = append(changed, id)
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE keep_losses SET due=?,ended=?,why=? WHERE id=?`, due, ended, n.why, l.id); err != nil {
			return false, err
		}
	}
	for part := range slices.Chunk(changed, 256) {
		if err := s.refreshNeeds(ctx, ` WHERE b.keep_id IN (`+marks(len(part))+`)`, anys(part)...); err != nil {
			return false, err
		}
		for _, id := range part {
			s.touchKeep(id)
		}
	}
	if lead == 0 {
		return false, nil
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO keep_repairs(content_key,account_fp,started) VALUES(?,?,?) ON CONFLICT(content_key,account_fp) DO UPDATE SET started=excluded.started`, h.ContentKey, lost.Account, ms(now)); err != nil {
		return false, err
	}
	_, err = s.addJob(ctx, Job{KeepID: lead, TitleKey: titles[lead].TitleKey, Kind: JobPutBack, ResumeRelease: repair.Encode()})
	if err != nil || record.outcome != "" {
		return err == nil, err
	}
	return true, s.record(ctx, now, HistoryEvent{Title: titles[lead].TitleKey, Event: EventRepairStarted, Name: h.Name, Size: h.Size})
}

// lostPick is what the job that puts h back for t carries: what the copy was
// chosen as, the file by its path and size, the number the episode had then,
// whether a person picked it, and the account it goes to.
func (s *Store) lostPick(ctx context.Context, t lostTitle, h Hold) (Pick, error) {
	about, _, err := s.About(ctx, t.KeepID, t.TitleKey)
	if err != nil {
		return Pick{}, err
	}
	target, err := json.Marshal(core.ReleaseTarget{ExactFile: t.FilePath, Season: about.Season, Episode: about.Episode, AbsoluteEpisode: about.Absolute})
	if err != nil {
		return Pick{}, err
	}
	rel := t.release(h)
	return Pick{Version: 1, Source: repairSource, Release: rel.ID, Content: rel.InfoHash, Target: string(target),
		Name: h.Name, Size: h.Size, Episode: about.id(), By: cmp.Or(t.BoundBy, BoundByMatch), FileSize: t.FileSize, Account: t.loss.account}, nil
}

// repairSource is the source of a release that is put back: Keep's own record.
const repairSource = "kept"
