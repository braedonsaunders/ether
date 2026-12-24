package keep

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The owner is told once of each thing that needs them (alertThing): a title or
// a show, as the attention list shows them, or an account. keep_alerts has a row
// for each, which only the leader writes, by comparing what warns now with what
// was there (DueAlerts, alertRow.after). A server that changes a warning wakes
// the leader (needsMoved); nothing else has to know of alerts.
const alertStep = 35

const (
	// alertEvery is how long a warning has to stand at least. All that is to be
	// told is due at full multiples of it, so a burst is one message.
	alertEvery = 10 * time.Minute
	// alertQuiet is how long a thing that was told and went stays known: back
	// within it, it is no news.
	alertQuiet = 24 * time.Hour
	// alertNames is how many titles a message names.
	alertNames = 5
	// alertPage bounds the warnings read at a time, and those remembered of one
	// thing to look at again when it is told.
	alertPage = 256
)

func init() {
	// told 0: due_at is when to tell. told 1: due_at is when to forget a thing
	// that went, null while it is there. ref is the title (titleRef), whose
	// keep can end and come again meanwhile, the account, or the question of a list
	// (listAsks) or of people (requestsAsk).
	store.Register("keep", alertStep, `
CREATE TABLE keep_alerts(
 kind TEXT NOT NULL,
 ref TEXT NOT NULL,
 told INTEGER NOT NULL DEFAULT 0,
 due_at BIGINT,
 PRIMARY KEY(kind,ref)
);
CREATE INDEX keep_alerts_due ON keep_alerts(due_at) WHERE due_at IS NOT NULL;
ALTER TABLE keep_account_freezes ADD COLUMN again_at BIGINT;
`)
}

// frozenAgain notes, once a reading was tried, that nothing has ended a freeze of
// its account that began at least one interval ago (again_at, the first such time),
// whether the provider answered or not. The owner is told only then: a provider
// that is away for an hour is no news.
func (s *Store) frozenAgain(ctx context.Context, account string, now time.Time) error {
	if ok, err := s.applied(ctx, "keep", alertStep); err != nil || !ok {
		return err
	}
	err := changed(s.db.ExecContext(ctx, `UPDATE keep_account_freezes SET again_at=? WHERE account_fp=? AND again_at IS NULL AND frozen_at<=?`, ms(now), account, ms(now.Add(-accountInterval))))
	if err == nil {
		s.changes.told.Add(1) // the leader compares; the list says nothing new
	} else if err == ErrStale {
		err = nil
	}
	return err
}

// AlertKind is what an Alert is about.
type AlertKind string

const (
	AlertTitles  AlertKind = "title"
	alertShow    AlertKind = "show"    // told with the titles
	AlertAccount AlertKind = "account" // it is full, paused or refuses, and titles wait for it
	AlertFrozen  AlertKind = "frozen"
	AlertList    AlertKind = "list"    // it grew suddenly, and its new titles wait for a yes
	AlertProfile AlertKind = "profile" // it is not there any more, and titles are kept with it
	// AlertRequests: people ask for titles, and nobody who can answer has seen it.
	AlertRequests AlertKind = "requests"
)

// alertThing is one thing the owner is told of; zero is none.
type alertThing struct {
	kind AlertKind
	ref  string
}

// titleRef names a title or show in the slot of its first row, whichever keep it has: a
// title is one thing in all its versions.
func titleRef(key core.RatingKey, slot string) string {
	if slot == AutoSlot {
		return key.String()
	}
	return key.String() + "/" + slot
}

func (a alertThing) compare(b alertThing) int {
	return cmp.Or(cmp.Compare(a.kind, b.kind), cmp.Compare(a.ref, b.ref))
}

type alertRow struct {
	told bool
	due  int64 // zero: none
}

// after is the row of a thing at now, there or not, nil for none. held: it is
// there and not to be told yet, so its time has not begun.
func (r *alertRow) after(there, held bool, now time.Time) *alertRow {
	switch {
	case r == nil || !r.told:
		if !there || held {
			return nil
		} else if r != nil {
			return r
		}
	case there && (r.due == 0 || r.due > ms(now)):
		return &alertRow{told: true}
	case !there && r.due == 0:
		return &alertRow{told: true, due: ms(now.Add(alertQuiet))}
	case !there && r.due > ms(now):
		return r
	case !there || held:
		return nil
	}
	step := alertEvery.Milliseconds()
	return &alertRow{due: (ms(now) + 2*step - 1) / step * step}
}

// Alert is one message to the owner.
type Alert struct {
	Kind     AlertKind
	Provider string // the account's
	// Count is the titles and shows that need the owner, that people ask for, or that
	// wait for the account; Refused those of them it refuses to choose files for.
	Count, Refused int
	First          []AlertTitle
	List           string // the source of the list that asks, for Count titles
	Profile        string // the name that is no profile's, which Count titles and shows have

	things  map[alertThing]int64 // when each was due
	members []int64              // keeps that warn for them
}

// AlertTitle is a title, or a show by the first of its episodes that warn.
type AlertTitle struct {
	Key, Show core.RatingKey
	Need      string // its job_need
	More      int    // of a show, how many other episodes warn
	Retry     bool   // a Retry can change something (OffersRetry)
	Blocked   bool   // the provider blocks its file for now
	Version   string // the further version it is about, by the household's name for it
}

// warning is a title of the attention index and what it is told under.
type warning struct {
	keep     int64
	title    int64  // its first row
	version  string // TitleRow.Version
	key      core.RatingKey
	need     JobOutcome
	thing    alertThing
	show     core.RatingKey
	provider string
	refused  bool
}

// warnings reads the titles that warn where, by keep. A title belongs to the
// account it waits for, else to itself if it is listed, else to its show. One
// that only a show keeps and that is not wanted any more, or whose show is gone,
// belongs to nothing.
func (s *Store) warnings(ctx context.Context, where string, args ...any) (out []warning, err error) {
	var slots []string
	if err = s.each(ctx, `SELECT keep_id,title_key,job_need,(SELECT COALESCE(version_of,id) FROM keep_titles WHERE id=keep_bindings.keep_id),(SELECT CASE WHEN version_of IS NULL THEN '' ELSE slot END FROM keep_titles WHERE id=keep_bindings.keep_id),
 (SELECT slot FROM keep_titles WHERE id=`+titleSQL("keep_bindings.keep_id")+`) FROM keep_bindings WHERE job_need<>''`+where, func(rows *sql.Rows) error {
		var w warning
		var slot string
		err := rows.Scan(&w.keep, &w.key, &w.need, &w.title, &w.version, &slot)
		out, slots = append(out, w), append(slots, slot)
		return err
	}, args...); err != nil || len(out) == 0 {
		return nil, err
	}
	ids := make([]int64, len(out))
	for i, w := range out {
		ids[i] = w.keep
	}
	reasons, in := map[int64][]Reason{}, `(`+marks(len(ids))+`)`
	if err = s.each(ctx, `SELECT k.id,r.reason,r.source FROM keep_titles k JOIN keep_reasons r ON r.keep_id=COALESCE(k.version_of,k.id) WHERE k.id IN `+in, func(rows *sql.Rows) error {
		var id int64
		var r Reason
		err := rows.Scan(&id, &r.Reason, &r.Source)
		reasons[id] = append(reasons[id], r)
		return err
	}, anys(ids)...); err != nil {
		return nil, err
	}
	type account struct {
		provider, fp string
		refused      bool
	}
	accounts := map[int64]account{}
	if err = s.each(ctx, `SELECT j.keep_id,j.selection_stop,j.wait_provider_id,j.wait_account_fp,COALESCE(d.provider_id,''),COALESCE(d.account_fp,'')
 FROM (`+latestJobsSQL(store.DialectOf(s.pool), `id,keep_id,selection_stop,wait_provider_id,wait_account_fp`, ` WHERE b.keep_id IN `+in)+`) j LEFT JOIN keep_dispatches d ON d.job_id=j.id`, func(rows *sql.Rows) error {
		var id int64
		var stop string
		var wait, add account
		err := rows.Scan(&id, &stop, &wait.provider, &wait.fp, &add.provider, &add.fp)
		if add.refused = stopRules[stop] == StopOnAccount; add.refused {
			wait = add
		}
		accounts[id] = wait
		return err
	}, anys(ids)...); err != nil {
		return nil, err
	}
	// A lost copy waits for the account that lost it, without a job.
	if ok, err := s.lossesKnown(ctx); err != nil {
		return nil, err
	} else if ok {
		if err := s.each(ctx, `SELECT l.keep_id,l.account_fp,COALESCE((SELECT MIN(i.provider_id) FROM keep_identities i WHERE i.account_fp=l.account_fp),'') FROM keep_losses l WHERE l.ended IS NULL AND l.why='`+lossWaitLong+`' AND l.keep_id IN `+in, func(rows *sql.Rows) error {
			var id int64
			var a account
			err := rows.Scan(&id, &a.fp, &a.provider)
			if accounts[id].fp == "" {
				accounts[id] = a
			}
			return err
		}, anys(ids)...); err != nil {
			return nil, err
		}
	}
	var unwanted []int64
	type kept struct {
		key  core.RatingKey
		slot string
	}
	shows := map[int64]kept{}
	for _, id := range ids {
		if !Listed(reasons[id]) {
			unwanted = append(unwanted, id)
			shows[ShowOf(reasons[id])] = kept{}
		}
	}
	if len(unwanted) > 0 {
		show := slices.Collect(maps.Keys(shows))
		if err = s.each(ctx, `SELECT id,title_key,slot FROM keep_titles WHERE scope='show' AND id IN (`+marks(len(show))+`)`, func(rows *sql.Rows) error {
			var id int64
			var k kept
			err := rows.Scan(&id, &k.key, &k.slot)
			shows[id] = k
			return err
		}, anys(show)...); err != nil {
			return nil, err
		}
		if unwanted, err = s.unwanted(ctx, unwanted); err != nil {
			return nil, err
		}
	}
	for i := range out {
		w, listed := &out[i], Listed(reasons[out[i].keep])
		show, a := shows[ShowOf(reasons[w.keep])], accounts[w.keep]
		switch {
		case !listed && (show.key == 0 || slices.Contains(unwanted, w.keep)):
		case a.fp != "" && (w.need == JobWaitedTooLong || w.need == JobSelectionStopped && a.refused):
			w.thing, w.provider, w.refused = alertThing{AlertAccount, a.fp}, a.provider, a.refused
		case listed:
			w.thing = alertThing{AlertTitles, titleRef(w.key, slots[i])}
		default:
			w.thing, w.show = alertThing{alertShow, titleRef(show.key, show.slot)}, show.key
		}
	}
	return out, nil
}

// alertNow is what warns of one thing.
type alertNow struct {
	first          warning
	count, refused int            // titles, each once in however many versions it warns
	titles         map[int64]bool // whether an account refused it
	members        []int64
	held           bool // not to be told yet
	list           string
}

// alertsNow reads all there is to tell, a page of the attention index at a time,
// and the things in its order, the frozen accounts last.
func (s *Store) alertsNow(ctx context.Context, configured map[string]string) (now map[alertThing]*alertNow, order []alertThing, err error) {
	now = map[alertThing]*alertNow{}
	for after := (warning{}); ; {
		page, err := s.warnings(ctx, titleScope+` AND (keep_id,title_key)>(?,?) ORDER BY keep_id,title_key`+limit(alertPage), after.keep, after.key)
		if err != nil {
			return nil, nil, err
		}
		for _, w := range page {
			if w.thing == (alertThing{}) {
				continue
			}
			n := now[w.thing]
			if n == nil {
				n = &alertNow{first: w, titles: map[int64]bool{}}
				now[w.thing], order = n, append(order, w.thing)
			}
			refused, met := n.titles[w.title]
			if !met {
				n.count++
			}
			if w.refused && !refused {
				n.refused++
			}
			n.titles[w.title] = refused || w.refused
			if len(n.members) < alertPage {
				n.members = append(n.members, w.keep)
			}
		}
		if len(page) < alertPage {
			break
		}
		after = page[len(page)-1]
	}
	// A frozen account is told of once it was so for an interval (frozenAgain)
	// and a provider in use is known to be it (RememberAccount), as the kept list
	// shows it at once. The titles that wait for it are told of only if they still
	// do when it is not frozen any more.
	inUse, err := s.freezes(ctx, configured)
	if err != nil {
		return nil, nil, err
	}
	err = s.each(ctx, `SELECT account_fp,again_at IS NOT NULL FROM keep_account_freezes ORDER BY account_fp`, func(rows *sql.Rows) error {
		var fp string
		var again bool
		err := rows.Scan(&fp, &again)
		n := &alertNow{held: true}
		if i := slices.IndexFunc(inUse, func(f freeze) bool { return f.account == fp }); again && i >= 0 {
			n.held, n.first.provider = false, inUse[i].provider
		}
		t := alertThing{AlertFrozen, fp}
		now[t], order = n, append(order, t)
		if waits := now[alertThing{AlertAccount, fp}]; waits != nil {
			waits.held = true
		}
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	gone, err := s.ProfilesGone(ctx)
	if err != nil {
		return nil, nil, err
	}
	for _, u := range gone {
		t := alertThing{AlertProfile, u.Name}
		now[t], order = &alertNow{count: u.Titles + u.Shows + u.Imports}, append(order, t)
	}
	if err := s.listsReady(ctx); errors.Is(err, ErrPending) {
		return now, order, nil
	} else if err != nil {
		return nil, nil, err
	}
	asks, err := s.asking(ctx)
	for _, t := range slices.SortedFunc(maps.Keys(asks), alertThing.compare) {
		now[t], order = asks[t], append(order, t)
	}
	return now, order, err
}

// asking are the questions that wait for an answer: of lists, and of people.
func (s *Store) asking(ctx context.Context) (map[alertThing]*alertNow, error) {
	out, err := s.listsAsk(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.requestsReady(ctx); errors.Is(err, ErrPending) {
		return out, nil
	} else if err != nil {
		return nil, err
	}
	asks, err := s.requestsAsk(ctx)
	maps.Copy(out, asks)
	return out, err
}

// listsAsk are the questions of lists that stand now. One that was answered is over,
// and the next one of the same list is another thing.
func (s *Store) listsAsk(ctx context.Context) (map[alertThing]*alertNow, error) {
	out := map[alertThing]*alertNow{}
	return out, s.each(ctx, `SELECT l.id,l.asked,l.source,COUNT(*) FROM keep_list_titles t JOIN keep_lists l ON l.id=t.list_id WHERE t.state='asking' GROUP BY l.id,l.asked,l.source`, func(rows *sql.Rows) error {
		var id, asked int64
		var n alertNow
		err := rows.Scan(&id, &asked, &n.list, &n.count)
		out[alertThing{AlertList, fmt.Sprintf("%d/%d", id, asked)}] = &n
		return err
	})
}

// NextAlert is when DueAlerts has something to do; zero for never. ErrPending
// until an upgrade has built the table.
func (s *Store) NextAlert(ctx context.Context) (time.Time, error) {
	if ok, err := s.applied(ctx, "keep", alertStep); err != nil || !ok {
		return time.Time{}, cmp.Or(err, ErrPending)
	}
	var at sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT MIN(due_at) FROM keep_alerts WHERE due_at IS NOT NULL`).Scan(&at)
	return fromMS(at.Int64), err
}

// DueAlerts compares what warns at now with what was there, stores the
// difference and returns what is due: one message for all titles and shows, and
// one for what people ask for, each account, each list that asks and each profile that is
// gone. configured has the credential of each provider in use.
func (s *Store) DueAlerts(ctx context.Context, now time.Time, configured map[string]string) ([]Alert, error) {
	if _, err := s.NextAlert(ctx); err != nil {
		return nil, err
	}
	writes := map[alertThing]*alertRow{}
	titles := Alert{Kind: AlertTitles, things: map[alertThing]int64{}}
	requests := Alert{Kind: AlertRequests, things: map[alertThing]int64{}}
	var accounts []Alert
	err := s.attention(ctx, func(s *Store) error {
		there, order, err := s.alertsNow(ctx, configured)
		if err != nil {
			return err
		}
		rows := map[alertThing]*alertRow{}
		if err := s.each(ctx, `SELECT kind,ref,told,COALESCE(due_at,0) FROM keep_alerts`, func(r *sql.Rows) error {
			var t alertThing
			var row alertRow
			err := r.Scan(&t.kind, &t.ref, &row.told, &row.due)
			rows[t] = &row
			return err
		}); err != nil {
			return err
		}
		for t := range rows {
			if there[t] == nil {
				order = append(order, t)
			}
		}
		for _, t := range order {
			n, row := there[t], rows[t]
			next := row.after(n != nil, n != nil && n.held, now)
			if next == nil && row != nil || next != nil && (row == nil || *next != *row) {
				writes[t] = next
			}
			if next == nil || next.told || next.due > ms(now) {
				continue
			}
			switch t.kind {
			case AlertTitles, alertShow:
				titles.things[t], titles.Count = next.due, titles.Count+1
				titles.members = append(titles.members, n.members...)
				if len(titles.First) < alertNames {
					titles.First = append(titles.First, AlertTitle{Key: n.first.key, Show: n.first.show, Need: string(n.first.need), More: n.count - 1, Version: n.first.version})
				}
			case AlertRequests:
				requests.things[t], requests.Count = next.due, requests.Count+1
				if len(requests.First) < alertNames {
					requests.First = append(requests.First, AlertTitle{Key: n.first.key})
				}
			default:
				a := Alert{Kind: t.kind, Provider: n.first.provider, Count: n.count, Refused: n.refused, List: n.list, things: map[alertThing]int64{t: next.due}, members: n.members}
				if t.kind == AlertProfile {
					a.Profile = t.ref
				}
				accounts = append(accounts, a)
			}
		}
		return s.alertActions(ctx, titles.First)
	})
	if err == nil && len(writes) > 0 {
		err = s.WithLeaderTx(ctx, func(tx *sql.Tx) error { return writeAlerts(ctx, tx, writes) })
	}
	if err != nil {
		return nil, err
	}
	for _, all := range []Alert{requests, titles} {
		if all.Count > 0 {
			accounts = append(accounts, all)
		}
	}
	return accounts, nil
}

func writeAlerts(ctx context.Context, tx *sql.Tx, writes map[alertThing]*alertRow) error {
	for _, t := range slices.SortedFunc(maps.Keys(writes), alertThing.compare) {
		var err error
		if row := writes[t]; row == nil {
			_, err = tx.ExecContext(ctx, `DELETE FROM keep_alerts WHERE kind=? AND ref=?`, t.kind, t.ref)
		} else {
			_, err = tx.ExecContext(ctx, `INSERT INTO keep_alerts(kind,ref,told,due_at) VALUES(?,?,?,NULLIF(CAST(? AS BIGINT),0))
 ON CONFLICT(kind,ref) DO UPDATE SET told=excluded.told,due_at=excluded.due_at`, t.kind, t.ref, store.BoolInt(row.told), row.due)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// alertActions fills in what the page offers for each title.
func (s *Store) alertActions(ctx context.Context, titles []AlertTitle) error {
	if len(titles) == 0 {
		return nil
	}
	keys := make([]core.RatingKey, len(titles))
	for i, t := range titles {
		keys[i] = t.Key
	}
	rows, _, err := s.readRows(ctx, Evidence{}, ` WHERE b.title_key IN (`+marks(len(keys))+`)`, anys(keys)...)
	for _, r := range rows {
		for i := range titles {
			if t := &titles[i]; t.Key == r.TitleKey && t.Version == r.Version && r.Active != nil {
				t.Retry, t.Blocked = OffersRetry(*r.Active, r.AddOpen), r.Active.SelectionStop == StopBlocked
			}
		}
	}
	return err
}

// TellAlert marks what a tells of as told and has queue write the message in the
// same transaction, under the leadership: it is told or still due. ErrStale when
// one of its things was told or is over by now.
func (s *Store) TellAlert(ctx context.Context, a Alert, queue func(context.Context, *sql.Tx) error) error {
	return s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
		st := s.WithTx(tx)
		var err error
		for _, t := range slices.SortedFunc(maps.Keys(a.things), alertThing.compare) {
			if err := changed(tx.ExecContext(ctx, `UPDATE keep_alerts SET told=1,due_at=NULL WHERE kind=? AND ref=? AND told=0 AND due_at=?`, t.kind, t.ref, a.things[t])); err != nil {
				return err
			}
		}
		left := maps.Clone(a.things)
		for part := range slices.Chunk(a.members, alertPage) {
			page, err := st.warnings(ctx, ` AND keep_id IN (`+marks(len(part))+`)`, anys(part)...)
			if err != nil {
				return err
			}
			for _, w := range page {
				delete(left, w.thing)
			}
		}
		var asks map[alertThing]*alertNow
		for t := range left {
			if t.kind == AlertList || t.kind == AlertRequests {
				if asks == nil {
					if asks, err = st.asking(ctx); err != nil {
						return err
					}
				}
				if asks[t] == nil {
					return ErrStale
				}
				continue
			}
			if t.kind == AlertProfile {
				gone, err := st.ProfilesGone(ctx)
				if err != nil {
					return err
				}
				if !slices.ContainsFunc(gone, func(u ProfileUse) bool { return u.Name == t.ref }) {
					return ErrStale
				}
				continue
			}
			var frozen bool
			if t.kind == AlertFrozen {
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_account_freezes WHERE account_fp=?)`, t.ref).Scan(&frozen); err != nil {
					return err
				}
			}
			if !frozen {
				return ErrStale
			}
		}
		return queue(ctx, tx)
	})
}
