package keep

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A title that has its copy takes a better one that the feeds bring, without a person
// and without a search. New rows of the feeds hint at the films and shows they can be
// of (seasonHints), as they do for what is missing. When there is nothing else to do
// the leader looks at one of these: what is better than a title's copy by its name,
// and is a release that Keep would take for it, becomes the written answer of an
// upgrade (Job.Automatic). The rest is that of every upgrade.
//
// This is slow by intent. One such job is at work in the household, and
// upgradesADay are begun in a day, whatever becomes of them; each tries upgradeTries
// releases at most. Without room on the accounts there is none, and as long as anything
// else is due none runs (WalkDueJobs). What was tried or offered is read from the
// title's own jobs (mayOffer), and how many there were from all jobs, once in a
// term. So a new leader goes on where the last one stopped.

const (
	// aCopy is the season of a hint for the titles of a film or show that have their
	// copies.
	aCopy = -2
	// upgradesADay is how many upgrades nobody pressed for are begun in a day.
	upgradesADay = 20
	upgradeDay   = 24 * time.Hour
	// offeredMost is how many releases one of them is offered.
	offeredMost = 10
	// refusedAgain is when a title is looked at again whose copy could not be replaced,
	// for a reason that passes.
	refusedAgain = time.Hour
	// jobsBack is how many jobs of a title are read for what they said.
	jobsBack = 32
)

// HeldCopy is a kept film or episode with a copy that a better one may take the place
// of, as it was read.
type HeldCopy struct {
	Vacancy // the title and its revisions; it misses nothing
	Content string
	Copy    core.KeepCopy
	own     bool // somebody keeps it by itself
	busy    bool // a job or an add of it is open, or its copy is known to be lost
}

// heldSQL is the one rule for that, on keep_bindings b, beside vacantSQL: the title has
// a copy that nobody chose by hand. Whether that can be replaced now is asked of the
// few that there is something better for (Refused).
const heldSQL = `b.hold_id IS NOT NULL AND b.bound_by<>'` + string(BoundByPick) + `'` + steadySQL

const heldCopySQL = `SELECT k.id,k.title_key,k.profile,b.story,k.revision,b.revision,h.content_key,COALESCE(NULLIF(` + namedSQL + `,''),h.name),b.file_path,b.file_size,
 EXISTS(SELECT 1 FROM keep_reasons r WHERE r.keep_id=k.id AND r.reason NOT IN ('` + ReasonMonitor + `','` + ReasonLeft + `')),
 (` + openWorkSQL + ` OR EXISTS(SELECT 1 FROM keep_losses l WHERE l.keep_id=b.keep_id AND l.ended IS NULL AND l.why<>'back'))
 FROM keep_titles k JOIN keep_bindings b ON b.keep_id=k.id AND b.title_key=k.title_key JOIN keep_holds h ON h.id=b.hold_id WHERE k.scope='title' AND k.slot='` + AutoSlot + `' AND ` + heldSQL + ` AND k.id IN `

// HeldCopies are those of the keeps.
func (s *Store) HeldCopies(ctx context.Context, keeps []int64) (out []HeldCopy, err error) {
	if ok, err := s.applied(ctx, "keep", everHeldStep, renumberStep, lossStep, upgradeStep); err != nil || !ok {
		return nil, err
	}
	for part := range slices.Chunk(keeps, 256) {
		if err := s.each(ctx, heldCopySQL+`(`+marks(len(part))+`)`, func(rows *sql.Rows) error {
			var c HeldCopy
			var story string
			err := rows.Scan(&c.KeepID, &c.TitleKey, &c.Profile, &story, &c.KeepRevision, &c.revision, &c.Content, &c.Copy.Name, &c.Copy.File, &c.Copy.Size, &c.own, &c.busy)
			c.About = parseStory(story, "")
			out = append(out, c)
			return err
		}, anys(part)...); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// heldCopies are those of the keeps that a query selects. It is asked first: in one
// statement with it PostgreSQL reads all titles.
func (s *Store) heldCopies(ctx context.Context, query string, args ...any) ([]HeldCopy, error) {
	keeps, err := s.readIDs(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return s.HeldCopies(ctx, keeps)
}

// Refused says whether the copy c may not be replaced now, whoever has a better one, and
// whether that passes. One that is not as it was read has to be compared again.
func (s *Store) Refused(ctx context.Context, c HeldCopy) (Refusal, error) {
	is, err := s.HeldCopies(ctx, []int64{c.KeepID})
	switch {
	case err != nil:
		return "", err
	case len(is) == 0:
		return RefusedEver, nil
	case is[0] != c:
		return RefusedNow, nil
	}
	return s.refused(ctx, c)
}

// refused is Refused for a copy that was just read.
func (s *Store) refused(ctx context.Context, c HeldCopy) (Refusal, error) {
	if c.busy {
		return RefusedNow, nil
	}
	err := s.upgradable(ctx, Job{KeepID: c.KeepID, TitleKey: c.TitleKey})
	if errors.Is(err, errNoCopy) {
		// A pin on another release keeps a title from being Ready as well.
		if pinned, perr := s.strictPin(ctx, c.TitleKey); perr != nil || pinned {
			err = cmp.Or(perr, ErrChosen)
		}
	}
	return refusal(err)
}

// The keeps of a film, and those of a show's episodes: that the show keeps, and that
// are kept by themselves, by their keys.
const (
	ofFilmSQL = `SELECT id FROM keep_titles WHERE title_key=? AND scope='title'`
	ofShowIn  = showEpisodesSQL + ` UNION SELECT id FROM keep_titles WHERE title_key>=? AND title_key<? AND scope='title'`
)

// fedCopies are the titles with a copy of a film, or of a show, that take what the
// feeds bring (takesFed), those of the last episodes first.
func (s *Store) fedCopies(ctx context.Context, root core.RatingKey) ([]HeldCopy, error) {
	if root.Kind() != core.KindShow {
		out, err := s.heldCopies(ctx, ofFilmSQL, int64(root))
		return slices.DeleteFunc(out, func(c HeldCopy) bool { return !c.own }), err
	}
	var sh showRow
	k, err := s.Find(ctx, root, ScopeShow, AutoSlot)
	if err == nil {
		sh, err = s.readShow(ctx, k.ID)
	}
	if err != nil && !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	first, last := core.RatingKey(0), core.RatingKey(0)
	if !root.Allocated() {
		first, last = core.EpisodeKey(root.TMDB(), 0, 0), core.EpisodeKey(root.TMDB()+1, 0, 0)
	}
	all, err := s.heldCopies(ctx, ofShowIn, showReason(k.ID).Source, int64(first), int64(last))
	if err != nil {
		return nil, err
	}
	its := map[int64]bool{}
	if sh.policy.Feeds {
		if its, err = s.filledCopies(ctx, sh, all); err != nil {
			return nil, err
		}
	}
	all = slices.DeleteFunc(all, func(c HeldCopy) bool { return !c.own && !its[c.KeepID] })
	slices.SortFunc(all, func(a, b HeldCopy) int { return cmp.Compare(b.TitleKey, a.TitleKey) })
	return all, nil
}

// filledCopies are those of the titles that the show does something for by itself
// (filledBy).
func (s *Store) filledCopies(ctx context.Context, sh showRow, of []HeldCopy) (map[int64]bool, error) {
	its := map[int64]bool{}
	for part := range slices.Chunk(of, 256) {
		ids := make([]int64, len(part))
		for i, c := range part {
			ids[i] = c.KeepID
		}
		filled, err := s.filledBy(ctx, sh, ids)
		if err != nil {
			return nil, err
		}
		for _, id := range filled {
			its[id] = true
		}
	}
	return its, nil
}

// What has copies that the feeds can better, all of it, for the names of its films and
// shows: once for a batch of new rows, however many titles these name. The shows are
// found by the range of their keys.
const (
	ownCopiesSQL = `SELECT k.title_key FROM keep_reasons r JOIN keep_titles k ON k.id=r.keep_id JOIN keep_bindings b ON b.keep_id=k.id AND b.title_key=k.title_key
 WHERE r.reason<>'monitor' AND r.reason<>'` + ReasonLeft + `' AND k.scope='title' AND k.slot='` + AutoSlot + `' AND b.hold_id IS NOT NULL AND b.bound_by<>'` + string(BoundByPick) + `'`
	copyShowsSQL = `SELECT title_key,monitor FROM keep_titles WHERE title_key>=? AND title_key<? AND scope='show' AND slot=?`
)

var copyShowsArgs = []any{int64(core.ShowKey(0)), int64(core.SeasonKey(0, 0)), AutoSlot}

func (s *Store) copyRoots(ctx context.Context) (map[core.RatingKey]bool, error) {
	out := map[core.RatingKey]bool{}
	behind := *s
	behind.db = store.WorkDB(ctx, s.pool)
	s = &behind
	if ok, err := s.applied(ctx, "keep", upgradeStep); err != nil || !ok {
		return out, err
	}
	if err := s.each(ctx, ownCopiesSQL, func(rows *sql.Rows) error {
		var key core.RatingKey
		err := rows.Scan(&key)
		if root := rootOf(key); root != 0 {
			out[root] = true
		}
		return err
	}); err != nil {
		return nil, err
	}
	return out, s.each(ctx, copyShowsSQL, func(rows *sql.Rows) error {
		var key core.RatingKey
		var monitor string
		var policy ShowPolicy
		err := rows.Scan(&key, &monitor)
		if json.Unmarshal([]byte(monitor), &policy) == nil && policy.Auto && policy.Feeds {
			out[key] = true
		}
		return err
	}, copyShowsArgs...)
}

// fedMost is how many keys of rows wait for the end of their batch. While what is kept
// cannot be read twice as many are remembered, and no more are heard.
const fedMost = 50000

// hintCopies hints at the films and shows with copies that the new rows can be of, once
// a batch of them was read. What is kept is read behind everybody else's work. A failure
// is told of, and tried again later: it holds up no other hint.
func (t *Seasons) hintCopies(ctx context.Context, now time.Time) error {
	h, feeds := &t.hints, t.feeds()
	if feeds == nil || t.Better == nil {
		h.fed = nil
	}
	if len(h.fed) == 0 || h.fresh && len(h.fed) < fedMost || now.Before(h.copiesAgain) {
		return nil
	}
	h.copiesAgain = now.Add(seasonRetry) // unless all of this works
	ctx = store.WithBackgroundDB(ctx)
	roots, err := t.Store.copyRoots(ctx)
	if err != nil {
		return err
	}
	if err := h.copies.read(ctx, feeds, slices.Sorted(maps.Keys(roots)), now); err != nil {
		return err
	}
	for key := range h.fed {
		for _, root := range h.copies.names[key] {
			h.hint(seasonKey{root, aCopy}, now)
		}
	}
	h.fed, h.copiesAgain = nil, time.Time{}
	return nil
}

// mayOffer reports whether an upgrade nobody presses for may be offered p, and from
// when, by what the title's jobs before it said (jobsOf). It is not offered again what
// one of them said no to (openTo), and not within a day what one of its own kind was
// offered at all. After that it is offered what is left: those the last one had no try
// for, or did not come to.
func mayOffer(before []Job, p Pick, now time.Time) (from time.Time, ok bool) {
	for _, j := range before {
		at, open := j.openTo(p, now)
		if !open {
			return time.Time{}, false
		}
		if offered, _ := j.Answer(); j.Automatic() && slices.ContainsFunc(offered, func(o Pick) bool { return o.Content == p.Content }) {
			if day := j.CreatedAt.Add(upgradeDay); day.After(at) && day.After(now) {
				at = day
			}
		}
		if at.After(from) {
			from = at
		}
	}
	return from, true
}

// jobsOf are the jobs of a title that count for what it is offered: as long as a row
// of the feeds does (fedFor).
func (s *Store) jobsOf(ctx context.Context, keep int64, title core.RatingKey, now time.Time) ([]Job, error) {
	jobs, err := s.jobs(ctx, `SELECT `+jobColumns+` FROM keep_jobs WHERE keep_id=? AND title_key=? ORDER BY id DESC`+limit(jobsBack), keep, int64(title))
	return slices.DeleteFunc(jobs, func(j Job) bool { return now.Sub(j.UpdatedAt) >= fedFor }), err
}

// upgradeTo begins the upgrade of the title c to one of these releases, best first, if
// it is as it was read and may have one; else no says why not. The caller has seen that
// it is the turn of one.
func (s *Store) upgradeTo(ctx context.Context, c HeldCopy, picks []Pick) (j Job, no Refusal, err error) {
	answer, err := json.Marshal(picks)
	if err != nil {
		return Job{}, "", err
	}
	err = s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
		in := s.WithTx(tx)
		no = RefusedEver
		k, err := lockKeep(ctx, tx, c.KeepID)
		if errors.Is(err, ErrNotFound) {
			return nil
		} else if err != nil {
			return err
		}
		if why, err := in.Refused(ctx, c); err != nil || why != "" {
			no = why
			return err
		}
		at, err := in.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		next := Job{KeepID: c.KeepID, TitleKey: c.TitleKey, Kind: JobUpgrade, ResumeRelease: withAnswer("", answer), RetryAt: at}
		if ok, err := in.permitted(ctx, next); err != nil || !ok {
			return err
		}
		var made bool
		if j, made, err = in.startUpgrade(ctx, k, c.TitleKey, searchAsk{now: c.About, better: upgradeAsk{revision: c.revision, profile: c.Profile}}, nil, next); err == nil && made {
			no = ""
		}
		return err
	})
	if errors.Is(err, ErrRenumbered) {
		return Job{}, RefusedEver, nil
	}
	if err != nil {
		return Job{}, "", err
	}
	if no == "" {
		s.wake(ctx)
	}
	return j, no, nil
}

// upgradeTurn is what a term knows of the upgrades nobody pressed for. Only the leader
// begins them, so what it has read once it keeps.
type upgradeTurn struct {
	read  bool
	last  int64       // the one that was begun last, or is at work; 0 for none
	begun []time.Time // within a day
}

// atWorkSQL reads the jobs that are not over, by the index keep_jobs_active, and
// jobsBackSQL walks back in the jobs of all titles.
const (
	atWorkSQL   = `SELECT id FROM keep_jobs WHERE status IN ('queued','running','waiting') AND keep_id>0 AND kind='upgrade' AND batch=''`
	jobsBackSQL = `SELECT id,created_at,CASE WHEN kind='upgrade' AND batch='' THEN 1 ELSE 0 END FROM keep_jobs WHERE id<? ORDER BY id DESC LIMIT 500`
)

func (u *upgradeTurn) readBack(ctx context.Context, s *Store, now time.Time) error {
	if u.read {
		return nil
	}
	ids, err := s.readIDs(ctx, atWorkSQL)
	if err != nil {
		return err
	}
	var begun []time.Time
	for before, more := int64(1<<62), true; more; {
		n := 0
		if err := s.each(ctx, jobsBackSQL, func(rows *sql.Rows) error {
			var made int64
			var ours bool
			err := rows.Scan(&before, &made, &ours)
			n++
			if more = now.Sub(fromMS(made)) < upgradeDay; ours && more {
				begun = append(begun, fromMS(made))
			}
			return err
		}, before); err != nil {
			return err
		}
		more = more && n == 500 && len(begun) < upgradesADay
	}
	slices.SortFunc(begun, time.Time.Compare)
	*u = upgradeTurn{read: true, begun: begun}
	if len(ids) > 0 {
		u.last = slices.Max(ids)
	}
	return nil
}

// upgradeRests is until when no upgrade is begun that nobody pressed for, zero if one
// may be now. room is when an account has some again.
func (t *Seasons) upgradeRests(ctx context.Context, room, now time.Time) (until time.Time, err error) {
	if !room.IsZero() {
		return room, nil
	}
	if t.UpgradesKnown != nil {
		if known, err := t.UpgradesKnown(ctx); err != nil || !known {
			return now.Add(knownRetry), err
		}
	}
	u := &t.upgrades
	if err := u.readBack(ctx, t.Store, now); err != nil {
		return now.Add(seasonRetry), err
	}
	if u.last != 0 {
		switch j, err := t.Store.Job(ctx, u.last); {
		case err != nil && !errors.Is(err, ErrNotFound):
			return now.Add(seasonRetry), err
		case err == nil && j.active():
			return now.Add(seasonRetry), nil // its end wakes sooner
		}
		u.last = 0
	}
	u.begun = slices.DeleteFunc(u.begun, func(at time.Time) bool { return now.Sub(at) >= upgradeDay })
	if len(u.begun) >= upgradesADay {
		return u.begun[0].Add(upgradeDay), nil
	}
	return time.Time{}, nil
}

// copyHint is the film or show with copies whose hint is due longest, once an upgrade
// may be begun, and when to ask again without one. One that an import brings in has none.
func (t *Seasons) copyHint(ctx context.Context, room, now time.Time) (due *seasonKey, next time.Time, err error) {
	var at time.Time
	for key, when := range t.hints.due {
		if key.season == aCopy && !t.importing[key.show] && (due == nil || cmp.Or(when.Compare(at), cmp.Compare(key.show, due.show)) < 0) {
			due, at = &key, when
		}
	}
	if due == nil {
		return nil, next, nil
	}
	if until, err := t.upgradeRests(ctx, room, now); err != nil || !until.IsZero() {
		return nil, until, err
	}
	if at.After(now) {
		return nil, at, nil
	}
	return due, next, nil
}

// lookAtCopies looks for the copies of a film or show at what the feeds brought, and
// begins the upgrade of one title at most. Without anything better nothing is written.
// After an error the hint stays (Next), but not for a title that cannot be judged by its
// settings: that is told of, and the others go on without it.
func (t *Seasons) lookAtCopies(ctx context.Context, root core.RatingKey, now time.Time) error {
	hint, feeds := seasonKey{root, aCopy}, t.feeds()
	if feeds == nil || t.Better == nil {
		delete(t.hints.due, hint)
		return nil
	}
	held, err := t.Store.fedCopies(ctx, root)
	if err != nil {
		return err
	}
	if len(held) == 0 {
		delete(t.hints.due, hint)
		return nil
	}
	again, loading, err := t.offerCopies(ctx, feeds, root, held, now)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var unjudged *UnjudgedError
	switch {
	case errors.Is(err, errLoading):
		err, loading = nil, true
	case errors.Is(err, core.ErrSourceUnavailable), errors.Is(err, core.ErrNotFound):
		err = nil // nobody can tell, and the next rows ask again
	case errors.As(err, &unjudged):
	case err != nil:
		return err
	}
	if t.hints.looks(hint, now); loading {
		t.hints.loads(hint, now)
	}
	if !again.IsZero() {
		t.hints.hint(hint, again)
	}
	return err
}

// UnjudgedError says that some titles could not be compared by their settings. It is
// told of, and these are passed over.
type UnjudgedError struct{ error }

func (e *UnjudgedError) Unwrap() error { return e.error }

// Unjudged says what becomes of a title whose comparison failed with err: it waits for
// what passes, as for Keep to be on, else it is passed over and said has why.
func Unjudged(said *error, err error) Filled {
	no, err := refusal(err)
	if no == RefusedNow {
		return FilledWaits
	}
	if err != nil && *said == nil {
		*said = &UnjudgedError{err}
	}
	return FilledSkipped
}

// offerCopies does so for the copies held of root. again is when to look once more:
// for the other titles after one was begun, or for what may be offered later.
func (t *Seasons) offerCopies(ctx context.Context, feeds *Feeds, root core.RatingKey, held []HeldCopy, now time.Time) (again time.Time, loading bool, err error) {
	giveWay := func() bool { return ctx.Err() != nil }
	rows, err := feeds.find(ctx, root, now, giveWay)
	if err != nil || rows == nil {
		return again, false, err
	}
	type of struct {
		HeldCopy
		rows []core.Release
	}
	var titles []of
	for i, c := range held {
		its := slices.DeleteFunc(slices.Clone(rows.offered), func(r core.Release) bool { return !mayHave(r, c.TitleKey, rows.anime, i < fedPart) })
		if len(its) > 0 {
			titles = append(titles, of{c, its})
		}
	}
	named := map[string][]core.Release{} // by their torrents
	for _, r := range rows.offered {
		named[r.TorrentInfoHash()] = append(named[r.TorrentInfoHash()], r)
	}
	var said error
	defer func() { err = cmp.Or(err, said) }()
	for part := range slices.Chunk(titles, fedPart) {
		if giveWay() {
			return again, loading, ctx.Err()
		}
		var asks []core.KeepSeasonEpisode
		var copies []HeldCopy
		var better []map[feedName]bool // for each of asks
		all, any := []core.Release(nil), map[feedName]bool{}
		for _, c := range part {
			title, err := feeds.Title(ctx, c.TitleKey)
			if errors.Is(err, core.ErrNotFound) || err == nil && (title == nil || title.Key != c.TitleKey || feedRoot(title) != root || c.About.Other(StoryOf(title))) {
				continue // its number is another's now, or nobody's
			} else if err != nil {
				return again, loading, err
			}
			since, takes := time.Time{}, func(core.Release) bool { return true }
			if feeds.When != nil {
				if since, takes, err = feeds.When(ctx, title); err != nil {
					return again, loading, err
				} else if takes == nil {
					continue
				}
			}
			good, err := t.betterRows(title, c.HeldCopy, slices.DeleteFunc(c.rows, func(r core.Release) bool { return !takes(r) }), named)
			if err != nil && Unjudged(&said, err) == FilledWaits {
				again = earliest(again, now.Add(refusedAgain))
			}
			if err != nil || len(good) == 0 {
				continue
			}
			left, err := t.Store.Replaced(ctx, c.KeepID)
			if err != nil {
				return again, loading, err
			}
			jobs, err := t.Store.jobsOf(ctx, c.KeepID, c.TitleKey, now)
			if err != nil {
				return again, loading, err
			}
			refusals, err := t.Store.Refusals(ctx, c.TitleKey)
			if err != nil {
				return again, loading, err
			}
			mine := map[feedName]bool{}
			var open []core.Release
			for _, r := range good {
				if hash := r.TorrentInfoHash(); hash == c.Content || left[hash] || refusals.Covers(c.KeepID, c.TitleKey, r, time.Time{}) {
					continue
				}
				from, ok := mayOffer(jobs, Pick{Release: r.ID, Content: r.TorrentInfoHash()}, now)
				if !ok {
					continue
				}
				if !from.IsZero() {
					again = earliest(again, from)
					continue
				}
				mine[nameOf(r)], open = true, append(open, r)
			}
			if len(mine) == 0 {
				continue
			}
			no, err := t.Store.Refused(ctx, c.HeldCopy)
			if err != nil {
				return again, loading, err
			}
			switch no {
			case RefusedNow:
				again = earliest(again, now.Add(refusedAgain))
			case "":
				for _, r := range open {
					if !any[nameOf(r)] {
						any[nameOf(r)], all = true, append(all, r)
					}
				}
				asks, copies = append(asks, core.KeepSeasonEpisode{Title: title, Profile: c.Profile, HomeSince: since}), append(copies, c.HeldCopy)
				better = append(better, mine)
			}
		}
		if len(asks) == 0 {
			continue
		}
		found := feeds.rank(ctx, asks, &foundRows{offered: all, private: rows.private, anime: rows.anime}, giveWay)
		gaps := feeds.gaps(ctx, asks, found)
		for i, r := range found {
			loading = loading || errors.Is(r.Err, errLoading)
			if r.Err != nil {
				continue
			}
			var picks []Pick
			for _, rel := range r.Eligible {
				p := fedPick(rel, StoryOf(asks[i].Title))
				p.Private = p.Private || rows.private[p.Content]
				if !better[i][nameOf(rel)] || !p.usable() || slices.Contains(gaps[i], p.Content) || slices.ContainsFunc(picks, func(o Pick) bool { return o.Content == p.Content }) {
					continue
				}
				if picks = append(picks, p); len(picks) == offeredMost {
					break
				}
			}
			if len(picks) == 0 {
				continue
			}
			switch j, no, err := t.Store.upgradeTo(ctx, copies[i], picks); {
			case err != nil:
				return again, loading, err
			case no == RefusedNow:
				again = earliest(again, now.Add(refusedAgain))
			case no == "":
				t.upgrades.last, t.upgrades.begun = j.ID, append(t.upgrades.begun, j.CreatedAt)
				return earliest(again, now.Add(seasonRetry)), loading, nil
			}
		}
	}
	return again, loading, nil
}

// feedName is a torrent by one of the names that feeds call it.
type feedName struct{ content, name string }

func nameOf(r core.Release) feedName { return feedName{r.TorrentInfoHash(), r.Name} }

// betterRows are those of rows that are better by their names than the copy c. A
// torrent under several names has to be better by one of them, and none that says what
// it is may say that it is not: also one that cannot be offered to the title. named has
// all rows by their torrents.
func (t *Seasons) betterRows(title *core.Title, c HeldCopy, rows []core.Release, named map[string][]core.Release) (good []core.Release, _ error) {
	said := map[string]core.KeepComparison{}
	says := func(name string) (is core.KeepComparison, err error) {
		is, ok := said[name]
		if !ok {
			is, err = t.Better(title, c.Profile, c.Copy, core.KeepCopy{Name: name})
			said[name] = is
		}
		return is, err
	}
	for _, r := range rows {
		hash := r.TorrentInfoHash()
		if hash == "" {
			continue
		}
		is, err := says(r.Name)
		if err != nil {
			return nil, err
		}
		for _, o := range named[hash] {
			if !is.Better {
				break
			}
			if other, err := says(o.Name); err != nil {
				return nil, err
			} else if !other.Better && other.Why != core.KeepWhyUnknownCandidate {
				is = other
			}
		}
		if is.Better {
			good = append(good, r)
		}
	}
	return good, nil
}

// mayHave reports whether a release can be of the title at key by the numbers in its
// name; the ranking says whether it is. Where these say nothing, as without a season or
// where others are used than the title's (others), it is asked about only for the last
// episodes, of a feed's rows.
func mayHave(r core.Release, key core.RatingKey, others, last bool) bool {
	in := r.Info
	switch {
	case key.Kind() == core.KindMovie:
		return true
	case key.Kind() != core.KindEpisode || key.Allocated() || others || len(in.Seasons) == 0 || in.CourRelative:
		return last
	}
	return slices.Contains(in.Seasons, key.Season()) && (len(in.Episodes) == 0 || slices.Contains(in.Episodes, key.Episode()))
}
