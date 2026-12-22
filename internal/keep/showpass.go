package keep

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A kept show has a policy, its reasons and a time to look at it (look_at).
// ReconcileShow compares what the show wants with what is kept for it, changes
// the difference a page at a time, and moves the time only after the last
// page. A press, an edit, a stop, a restart and an air date all go through it,
// and a pass that stopped anywhere is made again from the start: it finds a
// smaller difference.
//
// What a show wants is worked out anew on every pass (Monitored). What was
// held leaves only by a person: by the episode's own off, by the end of the
// show, or when a narrowing edit takes away what the policy before it wanted
// of today's episodes. That policy is in narrowed until a pass has finished.
// Without today's episodes a pass changes nothing but what a stop asks for.
//
// Every page locks the show first and goes on only while its revision is the
// one the pass read: every edit, press and stop raises it. looks counts the
// times somebody asked for a look, so one asked for during a pass is not lost.
const showPassStep = 34

// ShowStep is the version of Keep's schema a server has to know before shows
// are looked at beside it: one that does not lists their episodes one by one,
// and ends a show without them.
const ShowStep = showPassStep

func init() {
	// A member is an episode the catalogue has or had of the show, kept or
	// not. dated: airs_at is its own time, not one that later episodes set.
	// out: it is out, whatever airs_at says (Member.Out). choice is its own
	// 'on' or 'off'. external_id is who it is at the provider that numbers the
	// show, so that a choice stays with the episode when the numbers change.
	store.Register("keep", showPassStep, `
ALTER TABLE keep_titles ADD COLUMN look_at BIGINT;
ALTER TABLE keep_titles ADD COLUMN looks INTEGER NOT NULL DEFAULT 0;
ALTER TABLE keep_titles ADD COLUMN narrowed TEXT NOT NULL DEFAULT '';
CREATE INDEX keep_titles_look ON keep_titles(look_at,id) WHERE look_at IS NOT NULL;
CREATE TABLE keep_members(
 show_id INTEGER NOT NULL REFERENCES keep_titles(id) ON DELETE CASCADE,
 title_key INTEGER NOT NULL,
 external_id TEXT NOT NULL DEFAULT '',
 season INTEGER NOT NULL,
 episode INTEGER NOT NULL,
 airs_at INTEGER NOT NULL DEFAULT 0,
 dated INTEGER NOT NULL DEFAULT 0,
 out INTEGER NOT NULL DEFAULT 0,
 choice TEXT NOT NULL DEFAULT '',
 state TEXT NOT NULL,
 PRIMARY KEY(show_id,title_key)
);
`)
}

const (
	// showPage is the most episodes a page keeps or lets go, membersPage the
	// most it only writes down.
	showPage    = 64
	membersPage = 256
	// showLookEvery is the longest a show is not looked at. Nothing tells of a
	// change of the catalogue.
	showLookEvery = 24 * time.Hour
	// ShowRetry is when a show is looked at again that could not be read or
	// written.
	ShowRetry = 10 * time.Minute
)

// memberState is what became of a member at the last pass. Only a pass writes
// it, for counting; what may be done for an episode is asked of the policy.
type memberState string

const (
	memberMonitored memberState = "monitored"
	memberOff       memberState = "off"
	memberLeft      memberState = "left" // the catalogue has it no more
)

const (
	choiceOn  = "on"
	choiceOff = "off"
)

// memberRow is a row of keep_members.
type memberRow struct {
	key        core.RatingKey
	id         string
	season     int
	episode    int
	airsAt     int64
	dated, out bool
	choice     string
	state      memberState
}

// member is the episode as a policy sees it.
func (r memberRow) member() Member {
	m := Member{Season: r.season, AirsAt: fromMS(r.airsAt), Out: r.out}
	if r.choice != "" {
		on := r.choice == choiceOn
		m.Choice = &on
	}
	return m
}

// monitored is Monitored for a stored member.
func (r memberRow) monitored(p Policy) bool {
	yes, _ := Monitored(p, r.member())
	return yes
}

// anew is stored in the place of a policy that was narrowed when a show is
// kept again that nobody kept any more: whatever the new policy does not want
// goes, as if the end of the show had been seen to before.
const anew = `"stopped"`

// episodeID is who an episode is at the provider that numbers its show, as
// "tvdb:22"; empty if that is not known. The ids of other providers do not
// tell: they can still be the former episode's.
func episodeID(order core.EpisodeOrder, ids core.IDs) string {
	source, id := order.Normalized().Source, int64(0)
	switch source {
	case core.MetadataTMDB:
		id = ids.TMDB
	case core.MetadataTVDB:
		id = ids.TVDB
	}
	if id <= 0 {
		return ""
	}
	return fmt.Sprintf("%s:%d", source, id)
}

// sameEpisode reports whether two ids are one episode's, and whether that can
// be told: only if one provider gave both.
func sameEpisode(a, b string) (same, told bool) {
	by, _, ok := strings.Cut(a, ":")
	other, _, known := strings.Cut(b, ":")
	told = ok && known && by == other
	return told && a == b, told
}

// showRow is a kept show as a pass read it.
type showRow struct {
	id       int64
	key      core.RatingKey
	slot     string
	profile  string
	revision int64
	looks    int64
	policy   ShowPolicy
	narrowed *Policy // the policy before the first narrowing no pass has finished
	anew     bool    // or it was kept again after its end
	kept     bool    // somebody keeps it
	gone     bool    // there is no such show any more, only its episodes
}

// showKeep is an episode's keep that has the show as a reason.
type showKeep struct {
	id      int64
	key     core.RatingKey
	profile string
	about   string // who it is kept for (memberRow.id), if that is known
	listed  bool   // somebody else keeps it too
	held    bool   // it has or had a copy
	working bool   // a job is active
}

// showPlan is what a pass has to change.
type showPlan struct {
	moves     []memberRow      // members whose numbers changed: written together
	drops     []core.RatingKey // the places they left, with the moves
	rows      []memberRow
	attach    []core.RatingKey // to be kept for the show, in key order
	end       []int64          // the show is no reason any more
	endUnheld []int64          // nor for these, if there still never was a copy
	profile   []int64          // to get the show's
	idle      []int64          // held and not wanted: no work goes on
	next      time.Time        // the next episode wanted airs
}

// planShow is the one rule for what a show keeps and lets go. Without a list
// (the catalogue does not have the show, or has another one there) only a stop
// changes anything: everything else is asked of today's episodes.
func planShow(sh showRow, list *core.EpisodeList, stored []memberRow, keeps []showKeep, now time.Time) showPlan {
	var p showPlan
	kept := make(map[core.RatingKey]showKeep, len(keeps))
	for _, k := range keeps {
		kept[k.key] = k
	}
	if !sh.kept {
		for _, k := range keeps {
			p.end = append(p.end, k.id)
		}
		return p
	}
	if list == nil {
		return p
	}
	old := make(map[core.RatingKey]memberRow, len(stored))
	for _, r := range stored {
		old[r.key] = r
	}
	rows := maps.Clone(old)
	moved, unsettled, drops := takeList(rows, *list, kept)
	p.drops = drops
	for _, key := range slices.Sorted(maps.Keys(rows)) {
		if unsettled[key] {
			continue
		}
		r := rows[key]
		if r.state != memberLeft {
			r.state = memberOff
			if r.monitored(sh.policy.Policy) {
				r.state = memberMonitored
			}
			rows[key] = r
		}
		if moved[key] {
			p.moves = append(p.moves, r)
		} else if r != old[key] {
			p.rows = append(p.rows, r)
		}
		if r.state != memberMonitored {
			continue
		}
		k, has := kept[key]
		switch {
		case has && !k.listed && k.profile != sh.profile:
			p.profile = append(p.profile, k.id)
		case has:
		case !r.member().Aired(now):
			p.next = earliest(p.next, fromMS(r.airsAt))
		default:
			p.attach = append(p.attach, key)
		}
	}
	for _, k := range keeps {
		r, known := rows[k.key]
		if unsettled[k.key] && k.about != "" && k.about != r.id {
			// The rows of unsettled places are as they were, and this keep has
			// left its own already.
			r, known = memberRow{}, false
			for place := range unsettled {
				if own := rows[place]; own.id == k.about {
					r, known = own, true
				}
			}
			if !known {
				continue
			}
		}
		if known && r.state != memberLeft && r.monitored(sh.policy.Policy) {
			continue
		}
		switch {
		case sh.anew,
			known && r.choice == choiceOff,
			known && sh.narrowed != nil && r.monitored(*sh.narrowed) && !r.monitored(sh.policy.Policy):
			p.end = append(p.end, k.id)
		case !k.held:
			p.endUnheld = append(p.endUnheld, k.id)
		case !k.listed && k.working:
			p.idle = append(p.idle, k.id)
		}
	}
	return p
}

// takeList brings the members up to a list. An episode that is not in it has
// left only if its season is all there. One whose number changed takes its
// choice along: moved are the places that concerns, gone those nobody has now.
//
// Who an episode is is asked of one provider at a time. When another one
// numbers the show now, the catalogue's key says it, as for an id that is not
// known.
//
// A keep follows its episode by its own means. The places of episodes that
// moved are unsettled while a keep at one of them is about another episode than
// the one there now, or does not say which it is about (showKeep.about): they
// stay as they are, all of them, and nothing is kept there a second time.
// Otherwise a choice would meet the keep of another episode.
func takeList(rows map[core.RatingKey]memberRow, list core.EpisodeList, kept map[core.RatingKey]showKeep) (moved, unsettled map[core.RatingKey]bool, gone []core.RatingKey) {
	moved, unsettled = map[core.RatingKey]bool{}, map[core.RatingKey]bool{}
	at, times := map[string]core.RatingKey{}, map[string]int{}
	for key, r := range rows {
		if r.id != "" {
			at[r.id] = key
			times[r.id]++
		}
	}
	known, _ := members(list)
	fresh := make(map[core.RatingKey]memberRow, len(known))
	for i, m := range known {
		e := list.Episodes[i]
		own := earliest(e.AirDate, e.PlayableAt)
		r := memberRow{key: e.Key, id: episodeID(list.Order, e.IDs), season: e.Season, episode: e.Episode, airsAt: ms(m.AirsAt), dated: !own.IsZero() && own.Equal(m.AirsAt), out: m.Out}
		here, was := rows[e.Key]
		same, told := sameEpisode(r.id, here.id)
		switch from, elsewhere := at[r.id]; {
		case elsewhere && from != e.Key && times[r.id] == 1:
			r.choice = rows[from].choice
			moved[e.Key], moved[from] = true, true
		case was && (same || !told):
			r.choice = here.choice
			r.id = cmp.Or(r.id, here.id)
		}
		fresh[e.Key] = r
	}
	for place := range moved {
		k, held := kept[place]
		if !held {
			continue
		}
		now, there := fresh[place]
		if same, told := sameEpisode(k.about, now.id); k.about == "" || !there || told && !same {
			moved, unsettled = unsettled, moved
			break
		}
	}
	whole := map[int]bool{}
	for _, s := range list.Seasons {
		whole[s.Season] = s.Whole
	}
	for key, r := range rows {
		if _, there := fresh[key]; there || unsettled[key] {
			continue
		}
		if moved[key] {
			delete(rows, key)
			gone = append(gone, key)
			continue
		}
		// Of the specials nothing is said when no season 0 is listed.
		if all, listed := whole[r.season]; all || !listed && list.Listed && r.season > 0 {
			r.state = memberLeft
			rows[key] = r
		}
	}
	for key, r := range fresh {
		if !unsettled[key] {
			rows[key] = r
		}
	}
	slices.Sort(gone)
	return moved, unsettled, gone
}

const showSQL = `SELECT id,title_key,slot,profile,revision,looks,monitor,narrowed,created_at,EXISTS(SELECT 1 FROM keep_reasons WHERE keep_id=keep_titles.id) FROM keep_titles WHERE scope='show' AND id=?`

// readShow reads a show; one that is not there is gone.
func (s *Store) readShow(ctx context.Context, id int64) (showRow, error) {
	sh := showRow{id: id}
	var monitor, narrowed string
	var created int64
	err := s.db.QueryRowContext(ctx, showSQL, id).Scan(&sh.id, &sh.key, &sh.slot, &sh.profile, &sh.revision, &sh.looks, &monitor, &narrowed, &created, &sh.kept)
	if errors.Is(err, sql.ErrNoRows) {
		sh.gone = true
		return sh, nil
	}
	if err == nil {
		err = json.Unmarshal([]byte(monitor), &sh.policy)
	}
	if sh.anew = narrowed == anew; err == nil && narrowed != "" && !sh.anew {
		var before ShowPolicy
		err = json.Unmarshal([]byte(narrowed), &before)
		sh.narrowed = &before.Policy
	}
	if err != nil {
		return showRow{}, fmt.Errorf("keep: show %d: %w", id, err)
	}
	// Without a time every dated episode would be new.
	if sh.policy.Future && sh.policy.Since.IsZero() {
		sh.policy.Since = fromMS(created)
	}
	return sh, nil
}

const memberColumns = `title_key,external_id,season,episode,airs_at,dated,out,choice,state`

func scanMember(row interface{ Scan(...any) error }) (memberRow, error) {
	var r memberRow
	var dated, out int
	err := row.Scan(&r.key, &r.id, &r.season, &r.episode, &r.airsAt, &dated, &out, &r.choice, &r.state)
	r.dated, r.out = dated != 0, out != 0
	return r, err
}

func (s *Store) readMembers(ctx context.Context, show int64) (out []memberRow, err error) {
	err = s.each(ctx, `SELECT `+memberColumns+` FROM keep_members WHERE show_id=? ORDER BY title_key`, func(rows *sql.Rows) error {
		r, err := scanMember(rows)
		out = append(out, r)
		return err
	}, show)
	return out, err
}

// everHeldSQL is whether a binding b has or had a copy.
const everHeldSQL = `(b.hold_id IS NOT NULL OR b.ever_held=1)`

var showKeepsSQL = `SELECT k.id,k.title_key,k.profile,` + listedSQL("k.id") + `,EXISTS(SELECT 1 FROM keep_bindings b WHERE b.keep_id=k.id AND ` + everHeldSQL + `),
 EXISTS(SELECT 1 FROM keep_jobs j WHERE j.keep_id=k.id AND j.status IN ('queued','running','waiting'))
 FROM keep_titles k WHERE k.id IN (` + showEpisodesSQL + `) ORDER BY k.id`

func (s *Store) readShowKeeps(ctx context.Context, show int64) (out []showKeep, err error) {
	err = s.each(ctx, showKeepsSQL, func(rows *sql.Rows) error {
		var k showKeep
		err := rows.Scan(&k.id, &k.key, &k.profile, &k.listed, &k.held, &k.working)
		out = append(out, k)
		return err
	}, showReason(show).Source)
	return out, err
}

// ShowEpisodes reads what the catalogue has stored of a show's episodes.
type ShowEpisodes func(context.Context, core.RatingKey) (core.EpisodeList, error)

// ReconcileShow makes one pass over show id, or a part of one: at most pages
// pages that change something, of which it used some. While done is false the
// show stays due and it has to be called again. A show that is gone has its
// episodes let go. Its caller leads (AsLeader). A show that was edited in
// between is ErrStale, and due. Any other failure, of the catalogue or of a
// write, puts the show off (ShowRetry), so that it holds up nothing: then done
// is true beside the error. It is false if not even that could be written.
func (s *Store) ReconcileShow(ctx context.Context, id int64, episodes ShowEpisodes, pages int) (used int, done bool, err error) {
	sh := showRow{looks: math.MaxInt64} // whatever they are, if it cannot be read
	used, done, err = s.reconcileShow(ctx, id, &sh, episodes, pages)
	if err == nil || errors.Is(err, ErrStale) || ctx.Err() != nil {
		return used, done, err
	}
	var n int64
	later := s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
		at, err := s.WithTx(tx).DatabaseTime(ctx)
		if err != nil {
			return err
		}
		n, err = changedRows(tx.ExecContext(ctx, `UPDATE keep_titles SET look_at=? WHERE scope='show' AND id=? AND looks<=?`, ms(at.Add(ShowRetry)), id, sh.looks))
		return err
	})
	// Without a row it is a lost show, or one that is due again already.
	return used, later == nil && n > 0, errors.Join(err, later)
}

func (s *Store) reconcileShow(ctx context.Context, id int64, read *showRow, episodes ShowEpisodes, pages int) (used int, done bool, err error) {
	var sh showRow
	var stored []memberRow
	var keeps []showKeep
	var now time.Time
	if err := s.snapshot(ctx, func(st *Store) (err error) {
		if sh, err = st.readShow(ctx, id); err != nil {
			return err
		}
		if stored, err = st.readMembers(ctx, id); err != nil {
			return err
		}
		if keeps, err = st.readShowKeeps(ctx, id); err != nil {
			return err
		}
		now, err = st.DatabaseTime(ctx)
		return err
	}); err != nil {
		return 0, false, err
	}
	*read = sh
	var list *core.EpisodeList
	if sh.kept {
		switch l, err := episodes(ctx, sh.key); {
		case errors.Is(err, core.ErrNotFound):
		case err != nil:
			return 0, false, err
		case l.Show == sh.key: // else a link was followed to another show
			list = &l
		}
	}
	p := planShow(sh, list, stored, keeps, now)
	var work []func(*Store) error
	if len(p.moves)+len(p.drops) > 0 {
		work = append(work, func(st *Store) error { return st.moveMembers(ctx, sh, p.moves, p.drops) })
	}
	for part := range slices.Chunk(p.rows, membersPage) {
		work = append(work, func(st *Store) error { return st.writeMembers(ctx, sh, part) })
	}
	for part := range slices.Chunk(p.end, showPage) {
		work = append(work, func(st *Store) error { return st.letGo(ctx, sh, part, false) })
	}
	for part := range slices.Chunk(p.endUnheld, showPage) {
		work = append(work, func(st *Store) error { return st.letGo(ctx, sh, part, true) })
	}
	for part := range slices.Chunk(p.idle, showPage) {
		work = append(work, func(st *Store) error { return st.endWork(ctx, part) })
	}
	for part := range slices.Chunk(p.profile, showPage) {
		work = append(work, func(st *Store) error { return st.takeProfile(ctx, sh, part) })
	}
	for part := range slices.Chunk(p.attach, showPage) {
		work = append(work, func(st *Store) error { return st.keepForShow(ctx, sh, part) })
	}
	for _, change := range work {
		if used == pages {
			return used, false, nil
		}
		if err := s.showTx(ctx, sh, change); err != nil {
			return used, false, err
		}
		used++
	}
	if sh.gone {
		return used, true, nil
	}
	if err := s.showTx(ctx, sh, func(st *Store) error {
		if !sh.kept {
			return st.endShow(ctx, sh)
		}
		at := now.Add(showLookEvery)
		if !p.next.IsZero() && p.next.Before(at) {
			at = p.next
		}
		over := `narrowed='',`
		if list == nil {
			over = `` // what an edit takes away is still to be seen to
		}
		return changed(st.db.ExecContext(ctx, `UPDATE keep_titles SET `+over+`look_at=? WHERE id=? AND looks=?`, ms(at), sh.id, sh.looks))
	}); err != nil {
		return used, false, err
	}
	return used, true, nil
}

// showTx runs one page: with the show locked, if it is as the pass read it.
func (s *Store) showTx(ctx context.Context, sh showRow, change func(*Store) error) error {
	return s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
		if !sh.gone {
			var revision int64
			err := tx.QueryRowContext(ctx, `SELECT revision FROM keep_titles WHERE id=?`+store.ForUpdate(store.DialectOf(s.pool)), sh.id).Scan(&revision)
			if errors.Is(err, sql.ErrNoRows) || err == nil && revision != sh.revision {
				return ErrStale
			}
			if err != nil {
				return err
			}
		}
		return change(s.WithTx(tx))
	})
}

// endShow deletes a show nobody keeps, once no episode has it as a reason.
func (s *Store) endShow(ctx context.Context, sh showRow) error {
	if err := changed(s.db.ExecContext(ctx, `DELETE FROM keep_titles WHERE id=? AND looks=? AND NOT EXISTS(SELECT 1 FROM keep_reasons WHERE keep_id=keep_titles.id)
 AND NOT EXISTS(`+showEpisodesSQL+`)`, sh.id, sh.looks, showReason(sh.id).Source)); err != nil {
		return err
	}
	return s.evidence(ctx, s.db, EvidenceKeep(sh.id))
}

// showReason is the reason a show is for its episodes.
func showReason(id int64) Reason { return Reason{Reason: ReasonMonitor, Source: fmt.Sprint(id)} }

// values is the placeholders of rows with so many columns.
func values(rows, columns int) string {
	return strings.TrimSuffix(strings.Repeat(`(`+marks(columns)+`),`, rows), ",")
}

func (s *Store) writeMembers(ctx context.Context, sh showRow, rows []memberRow) error {
	args := make([]any, 0, 10*len(rows))
	for _, r := range rows {
		args = append(args, sh.id, r.key, r.id, r.season, r.episode, r.airsAt, store.BoolInt(r.dated), store.BoolInt(r.out), r.choice, r.state)
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO keep_members(show_id,`+memberColumns+`) VALUES `+values(len(rows), 10)+`
 ON CONFLICT(show_id,title_key) DO UPDATE SET external_id=excluded.external_id,season=excluded.season,episode=excluded.episode,
 airs_at=excluded.airs_at,dated=excluded.dated,out=excluded.out,choice=excluded.choice,state=excluded.state`, args...)
	return err
}

// moveMembers writes every member that changed its place in one transaction:
// a choice in the middle of a swap would be nobody's.
func (s *Store) moveMembers(ctx context.Context, sh showRow, moves []memberRow, drops []core.RatingKey) error {
	for part := range slices.Chunk(moves, membersPage) {
		if err := s.writeMembers(ctx, sh, part); err != nil {
			return err
		}
	}
	for part := range slices.Chunk(drops, membersPage) {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM keep_members WHERE show_id=? AND title_key IN (`+marks(len(part))+`)`, append([]any{sh.id}, anys(part)...)...); err != nil {
			return err
		}
	}
	return nil
}

// lockKeeps locks the films and episodes a page changes, by ID.
func (s *Store) lockKeeps(ctx context.Context, ids []int64) error {
	if store.DialectOf(s.pool) != store.Postgres {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `SELECT id FROM keep_titles WHERE id IN (`+marks(len(ids))+`) ORDER BY id FOR UPDATE`, anys(ids)...)
	return err
}

// readIDs reads a column of keep IDs.
func (s *Store) readIDs(ctx context.Context, query string, args ...any) (ids []int64, err error) {
	err = s.each(ctx, query, func(rows *sql.Rows) error {
		var id int64
		err := rows.Scan(&id)
		ids = append(ids, id)
		return err
	}, args...)
	return ids, err
}

// keepForShow keeps episodes for the show: one that somebody keeps already
// gets the show as another reason and stays as it is, any other a keep with
// the show's profile, no copy and no job. Those that exist are locked by ID
// before new ones are made, in key order. One that a person keeps in the
// middle of this is left to the next pass, which then follows at once.
func (s *Store) keepForShow(ctx context.Context, sh showRow, keys []core.RatingKey) error {
	type keep struct {
		id  int64
		key core.RatingKey
	}
	var all, made []keep
	into := func(out *[]keep) func(*sql.Rows) error {
		return func(rows *sql.Rows) error {
			var k keep
			err := rows.Scan(&k.id, &k.key)
			*out = append(*out, k)
			return err
		}
	}
	if err := s.each(ctx, `SELECT id,title_key FROM keep_titles WHERE scope='title' AND slot=? AND title_key IN (`+marks(len(keys))+`) ORDER BY id`+store.ForUpdate(store.DialectOf(s.pool)), into(&all), append([]any{sh.slot}, anys(keys)...)...); err != nil {
		return err
	}
	var evidence []string
	there := map[core.RatingKey]bool{}
	for _, k := range all {
		there[k.key] = true
		evidence = append(evidence, EvidenceKeep(k.id)) // its entry of the Ready record gets a show
	}
	now := ms(s.now())
	var args []any
	for _, key := range keys {
		if !there[key] {
			args = append(args, key, ScopeTitle, sh.slot, sh.profile, now, now)
		}
	}
	if len(args) > 0 {
		if err := s.each(ctx, `INSERT INTO keep_titles(title_key,scope,slot,profile,created_at,updated_at) VALUES `+values(len(args)/6, 6)+`
 ON CONFLICT(title_key,scope,slot) DO NOTHING RETURNING id,title_key`, into(&made), args...); err != nil {
			return err
		}
	}
	if len(made) > 0 {
		args = args[:0]
		for _, k := range made {
			args = append(args, k.id, k.key)
		}
		if _, err := s.db.ExecContext(ctx, `INSERT INTO keep_bindings(keep_id,title_key) VALUES `+values(len(made), 2), args...); err != nil {
			return err
		}
	}
	if all = append(all, made...); len(all) < len(keys) {
		if _, err := s.db.ExecContext(ctx, `UPDATE keep_titles SET looks=looks+1 WHERE id=?`, sh.id); err != nil || len(all) == 0 {
			return err
		}
	}
	r := showReason(sh.id)
	args = args[:0]
	events := make([]HistoryEvent, 0, len(all))
	for _, k := range all {
		args = append(args, k.id, r.Reason, r.Source, now)
		events = append(events, HistoryEvent{Title: k.key, Event: EventKept, Detail: HistoryDetail{Reason: r.Reason}})
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO keep_reasons(keep_id,reason,source,created_at) VALUES `+values(len(all), 4)+` ON CONFLICT DO NOTHING`, args...); err != nil {
		return err
	}
	if err := s.recordNow(ctx, events...); err != nil {
		return err
	}
	if len(evidence) == 0 {
		return nil // an empty keep makes nothing Ready
	}
	s.tellList()
	return s.evidence(ctx, s.db, evidence...)
}

// letGo takes the show from the reasons of keeps; those it leaves without one
// end. With unheld, one that got a copy meanwhile stays as it is.
func (s *Store) letGo(ctx context.Context, sh showRow, ids []int64, unheld bool) error {
	if err := s.lockKeeps(ctx, ids); err != nil {
		return err
	}
	without := func(ids, of []int64) []int64 {
		return slices.DeleteFunc(slices.Clone(ids), func(id int64) bool { return slices.Contains(of, id) })
	}
	if unheld {
		held, err := s.readIDs(ctx, `SELECT b.keep_id FROM keep_bindings b WHERE b.keep_id IN (`+marks(len(ids))+`) AND `+everHeldSQL, anys(ids)...)
		if err != nil {
			return err
		}
		if ids = without(ids, held); len(ids) == 0 {
			return nil
		}
	}
	r, in := showReason(sh.id), ` IN (`+marks(len(ids))+`)`
	if _, err := s.db.ExecContext(ctx, `DELETE FROM keep_reasons WHERE reason=? AND source=? AND keep_id`+in, append([]any{r.Reason, r.Source}, anys(ids)...)...); err != nil {
		return err
	}
	stay, err := s.readIDs(ctx, `SELECT DISTINCT keep_id FROM keep_reasons WHERE keep_id`+in, anys(ids)...)
	if err != nil {
		return err
	}
	if len(stay) > 0 {
		s.tellList()
		if err := s.recordStopped(ctx, stay, r, false); err != nil {
			return err
		}
	}
	if ids = without(ids, stay); len(ids) > 0 {
		if err := s.endKeeps(ctx, ids, r); err != nil {
			return err
		}
	}
	return s.evidence(ctx, s.db, EvidenceShow(sh.id))
}

// endWork cancels the active jobs of keeps only a show has. One that runs or is
// due ends by itself (wanted); one that is parked for good never would.
func (s *Store) endWork(ctx context.Context, ids []int64) error {
	if err := s.lockKeeps(ctx, ids); err != nil {
		return err
	}
	jobs, err := s.lockIDs(ctx, `SELECT id FROM keep_jobs WHERE keep_id IN (`+marks(len(ids))+`) AND status IN ('queued','running','waiting') AND NOT `+listedSQL("keep_jobs.keep_id"), anys(ids)...)
	if err != nil {
		return err
	}
	if _, err := s.byIDs(ctx, cancelActive+` WHERE id`, jobs); err != nil {
		return err
	}
	return s.refreshJobs(ctx, jobs)
}

// takeProfile gives the keeps only the show has its profile, as an edit of
// each would (Update).
func (s *Store) takeProfile(ctx context.Context, sh showRow, ids []int64) error {
	if err := s.lockKeeps(ctx, ids); err != nil {
		return err
	}
	in := ` IN (` + marks(len(ids)) + `)`
	// One a person has taken up meanwhile stays as it is, its job too.
	given, err := s.readIDs(ctx, `UPDATE keep_titles SET profile=?,revision=revision+1,updated_at=? WHERE id`+in+` AND NOT `+listedSQL("keep_titles.id")+` RETURNING id`, append([]any{sh.profile, ms(s.now())}, anys(ids)...)...)
	if err != nil || len(given) == 0 {
		return err
	}
	parked, err := s.lockParked(ctx, `keep_id IN (`+marks(len(given))+`)`, anys(given)...)
	if err != nil {
		return err
	}
	if _, err := s.byIDs(ctx, releaseSQL, parked); err != nil {
		return err
	}
	return s.evidence(ctx, s.db, EvidenceShow(sh.id))
}

// LookAt has a kept show looked at as soon as may be: something changed that
// its pass goes by. For a show nobody keeps it does nothing.
func (s *Store) LookAt(ctx context.Context, show core.RatingKey) error {
	asked := false
	err := s.tx(ctx, func(tx *sql.Tx) error {
		at, err := s.WithTx(tx).DatabaseTime(ctx)
		if err != nil {
			return err
		}
		n, err := changedRows(tx.ExecContext(ctx, `UPDATE keep_titles SET looks=looks+1,look_at=? WHERE scope='show' AND title_key=?`, ms(at), show))
		if asked = err == nil && n > 0; !asked {
			return err
		}
		return s.notify(ctx, tx)
	})
	if asked && err == nil {
		s.wake(ctx)
	}
	return err
}

const (
	dueShowsSQL = `SELECT id FROM keep_titles WHERE look_at IS NOT NULL AND look_at<=? ORDER BY look_at,id`
	nextLookSQL = `SELECT look_at FROM keep_titles WHERE look_at IS NOT NULL ORDER BY look_at LIMIT 1`
)

// DueShows are up to n kept shows whose time to be looked at has come, the
// longest due first.
func (s *Store) DueShows(ctx context.Context, n int) ([]int64, error) {
	if ok, err := s.applied(ctx, "keep", everHeldStep, showReasonsStep, showPassStep); err != nil || !ok {
		return nil, err
	}
	at, err := s.DatabaseTime(ctx)
	if err != nil {
		return nil, err
	}
	return s.readIDs(ctx, dueShowsSQL+limit(n), ms(at))
}

// NextShowLook is when the first kept show is to be looked at; zero for none.
func (s *Store) NextShowLook(ctx context.Context) (time.Time, error) {
	if ok, err := s.applied(ctx, "keep", everHeldStep, showReasonsStep, showPassStep); err != nil || !ok {
		return time.Time{}, err
	}
	var at int64
	err := s.db.QueryRowContext(ctx, nextLookSQL).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	return time.UnixMilli(max(at, 1)), err
}

// LostShows are the shows that episodes are kept for and that are gone: a
// server of an older version ends a show without them.
func (s *Store) LostShows(ctx context.Context) ([]int64, error) {
	if ok, err := s.applied(ctx, "keep", everHeldStep, showReasonsStep, showPassStep); err != nil || !ok {
		return nil, err
	}
	lost := map[int64]bool{}
	if err := s.each(ctx, `SELECT DISTINCT source FROM keep_reasons WHERE reason='monitor'`, func(rows *sql.Rows) error {
		var source string
		err := rows.Scan(&source)
		if id := ShowOf([]Reason{{ReasonMonitor, source}}); id != 0 {
			lost[id] = true
		}
		return err
	}); err != nil {
		return nil, err
	}
	for part := range slices.Chunk(slices.Sorted(maps.Keys(lost)), 256) {
		there, err := s.readIDs(ctx, `SELECT id FROM keep_titles WHERE scope='show' AND id IN (`+marks(len(part))+`)`, anys(part)...)
		if err != nil {
			return nil, err
		}
		for _, id := range there {
			delete(lost, id)
		}
	}
	return slices.Sorted(maps.Keys(lost)), nil
}
