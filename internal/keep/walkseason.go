package keep

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// The turn of a season in a list of titles: one search for all of its episodes, as a
// person can press it, that asks everybody once. It goes on in the loop of the seasons,
// since nobody who presses waits for that, and the next title follows when it has ended.
//
// What it finds for episodes that miss their copy is taken by the season's own turn, as
// what Keep finds by itself is. So it is made only for a show that has that done (Auto), of
// whose sources one has torrents. Else its answers would be for nobody, and its episodes
// go into the list one by one, as those do that cannot be searched by their season.
//
// It is the search for a better copy too, of each episode that a Search would look for one
// for. What is better by its name becomes the written answer of an upgrade, as with the
// feeds (copyfed.go), which asks nobody again.

// listedSeason is what became of the turn of a season.
type listedSeason struct {
	walkEnd
	silent *core.SourceAnswers // of a search that no source answered (silentTurn)
	until  time.Time           // else a person's search of the season comes first, until then
	said   error               // why some of its episodes got nothing, to be told of
}

// Season does the turn of a season if one has it. It is called by the loop of the
// seasons, beside Next. did says that the list goes on.
func (w *Walks) Season(ctx context.Context) (did bool, err error) {
	t := w.season.Load()
	if t == nil {
		return false, nil
	}
	s := w.Service.Store
	var there bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_walk_titles WHERE id=? AND begun_at>0)`, t.id).Scan(&there); err != nil {
		return false, err
	}
	if there {
		end, err := w.searchSeason(ctx, seasonKey{t.Key, t.Season})
		if err == nil {
			err = w.endSeason(ctx, *t, end)
		}
		if err != nil {
			written, err := s.failedTurn(ctx, &w.seasonFailed, *t, err)
			if written {
				w.season.Store(nil)
			}
			return written, err
		}
		w.season.Store(nil)
		return true, end.said
	}
	w.season.Store(nil)
	return true, nil
}

func (w *Walks) endSeason(ctx context.Context, t walkTitle, end listedSeason) error {
	s := w.Service.Store
	now, err := s.DatabaseTime(ctx)
	switch {
	case err != nil:
		return err
	case end.silent != nil:
		return w.silentTurn(ctx, t, end.silent, false, now)
	case !end.until.IsZero():
		return s.backTurn(ctx, t, now, end.until)
	case end.passed == "":
		w.vain.Store(0)
	}
	return s.endTurn(ctx, t, end.walkEnd)
}

// searchSeason is the search of a season for a list.
func (w *Walks) searchSeason(ctx context.Context, season seasonKey) (end listedSeason, err error) {
	s := w.Service
	if s.ReviewSeason == nil || s.Season == nil || s.CatalogTitle == nil {
		return end, ErrSearchFailed
	}
	if ok, err := s.Store.applied(ctx, "keep", 22, seasonStep, seasonAutoStep, seasonTurnStep); err != nil || !ok {
		return end, errors.Join(err, ErrPending)
	}
	ctx, done, ok := s.enter(ctx)
	if !ok {
		return end, ErrClosing
	}
	defer done()
	ctx, stop := context.WithTimeout(ctx, seasonDeadline)
	defer stop()
	numbers, err := s.numbers(ctx, season.show)
	if err != nil {
		return end, err
	}
	var members, missing, held []seasonEpisode
	var takes bool
	if err := s.Store.snapshot(ctx, func(st *Store) (err error) {
		if members, err = st.seasonKeeps(ctx, season, nil, numbers); err != nil {
			return err
		}
		if missing, err = st.withoutCopy(ctx, slices.Clone(members)); err != nil {
			return err
		}
		takes, err = st.showTakes(ctx, season.show)
		return err
	}); err != nil {
		return end, err
	}
	served := func(e seasonEpisode) bool {
		has, known := s.Store.seasonSources(e.keep.Profile)
		return has && known
	}
	misses := map[int64]bool{}
	for _, e := range missing {
		misses[e.keep.ID] = true
	}
	for _, e := range members {
		if !misses[e.keep.ID] {
			held = append(held, e)
		}
	}
	missing, _ = s.rankedEpisodes(ctx, season, nil, missing)
	held, _ = s.rankedEpisodes(ctx, season, nil, held)
	var pressed *core.Title
	var better map[core.RatingKey]searchAsk
	if at := slices.IndexFunc(missing, served); at >= 0 && takes {
		pressed = missing[at].title
	}
	if pressed != nil || len(missing) == 0 && len(held) > 0 {
		var none Passed
		if better, none, err = w.wantBetter(ctx, held); err != nil {
			return end, err
		}
		if pressed == nil && len(better) == 0 {
			end.passed = none
			return end, nil
		}
		if pressed == nil {
			pressed = held[slices.IndexFunc(held, func(e seasonEpisode) bool { _, ok := better[e.keep.TitleKey]; return ok })].title
		}
	}
	if pressed == nil {
		if end.each, err = s.outNow(ctx, members); err == nil && len(end.each) == 0 {
			end.passed = PassedUnwanted
		}
		end.instead = len(end.each) > 0
		return end, err
	}
	id := listBatch + rand.Text()
	start := &listStart{}
	kept, reserved, err := s.Store.startSeason(ctx, season, id, pressed, numbers, nil, start)
	if errors.Is(err, ErrNotFound) {
		end.passed = PassedUnwanted
		return end, nil
	} else if err != nil {
		return end, err
	}
	if !reserved {
		if end.until = start.notBefore; start.answered {
			end.passed, end.until = PassedRecent, time.Time{}
		}
		return end, nil
	}
	// Those that miss a copy come first, for the time can be over before all are ranked.
	first := func(e seasonEpisode) bool { return misses[e.keep.ID] }
	kept = slices.Concat(slices.DeleteFunc(slices.Clone(kept), func(e seasonEpisode) bool { return !first(e) }), slices.DeleteFunc(kept, first))
	search := seasonEnd{list: true}
	search.episodes, search.late = s.rankedEpisodes(ctx, season, nil, kept)
	// The season's own turn takes torrents. An episode for which only NZBs were found
	// goes on by itself, as do those that the search had no time for.
	taken := func(r core.Release) bool { return r.TorrentInfoHash() != "" }
	copies := map[int64]HeldCopy{}
	if len(better) > 0 {
		var ids []int64
		for _, ask := range better {
			ids = append(ids, ask.better.keep)
		}
		of, err := s.Store.HeldCopies(ctx, ids)
		if err != nil {
			return end, err
		}
		for _, c := range of {
			copies[c.KeepID] = c
		}
	}
	offered, rows := make([]bool, len(search.episodes)), map[int64][]core.Release{}
	search.each = func(i int, r core.KeepSeasonReview) {
		e := search.episodes[i]
		offered[i] = first(e) && slices.ContainsFunc(r.Eligible, taken)
		if c, ok := copies[e.keep.ID]; ok {
			for _, r := range r.Eligible {
				if is, err := w.Better(e.title, e.keep.Profile, c.Copy, core.KeepCopy{Name: r.Name}); err != nil || is.Better { // upgradeEach tells of an error
					rows[e.keep.ID] = append(rows[e.keep.ID], r)
				}
			}
		}
	}
	result, failed, err := s.runSeason(core.WithListSearch(ctx), season, id, search)
	switch {
	case err != nil:
		return end, err
	case ctx.Err() != nil:
		return end, ctx.Err()
	case result.answers.Noted() && !result.answered():
		end.silent = result.answers
		return end, nil
	case result.unasked():
		end.passed = PassedNoSource
		return end, nil
	case failed != nil:
		end.passed, end.said = PassedFailed, failed
		return end, nil
	}
	var alone []seasonEpisode
	for i, e := range result.episodes {
		if !first(e) || !e.found {
			continue
		}
		if offered[i] {
			end.began = true
		} else {
			alone = append(alone, e)
		}
	}
	for _, e := range result.late {
		if first(e) {
			alone = append(alone, e)
		}
	}
	if end.each, err = s.outNow(ctx, alone); err != nil {
		return end, err
	}
	n, err := w.upgradeEach(ctx, better, result.episodes, rows, &end.said)
	end.began = end.began || n > 0
	return end, err
}

// wantBetter are the asks for a better copy of the episodes for which a Search would look
// for one, by their titles. Without any none says why that is so.
func (w *Walks) wantBetter(ctx context.Context, held []seasonEpisode) (asks map[core.RatingKey]searchAsk, none Passed, err error) {
	asks = map[core.RatingKey]searchAsk{}
	for _, e := range held {
		if _, asked := asks[e.keep.TitleKey]; asked {
			continue // in another version: the Search is for the first
		}
		ask, err := w.Service.askSearch(ctx, e.keep.TitleKey)
		if err != nil {
			return nil, "", err
		}
		why, passes := PassedTarget, true
		if !ask.better.reached {
			why, passes = passedFor(ask.better.no)
		}
		switch {
		case ask.better.no == nil && !ask.better.reached && w.Better != nil:
			ask.list = true
			asks[e.keep.TitleKey] = ask
		case ask.better.no != nil && !passes:
			return nil, "", ask.better.no
		default:
			none = cmp.Or(none, why, PassedUnknown)
		}
	}
	return asks, none, nil
}

// upgradeEach begins the upgrade of each episode that asks for a better copy, for which the
// search found one by its name. said is why one could not be compared.
func (w *Walks) upgradeEach(ctx context.Context, asks map[core.RatingKey]searchAsk, episodes []seasonEpisode, found map[int64][]core.Release, said *error) (begun int, err error) {
	s := w.Service.Store
	for _, e := range episodes {
		ask, ok := asks[e.keep.TitleKey]
		if !ok || ask.better.keep != e.keep.ID {
			continue
		}
		held, err := s.HeldCopies(ctx, []int64{e.keep.ID})
		if err != nil {
			return begun, err
		}
		if len(held) == 0 {
			continue
		}
		left, err := s.Replaced(ctx, e.keep.ID)
		if err != nil {
			return begun, err
		}
		refusals, err := s.Refusals(ctx, e.keep.TitleKey)
		if err != nil {
			return begun, err
		}
		var rows []core.Release
		for _, r := range found[e.keep.ID] {
			if hash := r.TorrentInfoHash(); hash != "" && (hash == held[0].Content || left[hash]) || refusals.Covers(e.keep.ID, e.keep.TitleKey, r, time.Time{}) {
				continue
			}
			is, err := w.Better(e.title, e.keep.Profile, held[0].Copy, core.KeepCopy{Name: r.Name})
			if err != nil {
				Unjudged(said, err)
				break
			}
			if is.Better {
				rows = append(rows, r)
			}
		}
		var later func(core.Release) (core.Release, bool)
		if w.Later != nil {
			later = w.Later()
		}
		picks := FoundPicks(rows, later)
		if len(picks) == 0 {
			continue
		}
		if ask.answer, err = json.Marshal(picks); err != nil {
			return begun, err
		}
		err = s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
			if _, err := w.Service.actIn(ctx, tx, e.keep.TitleKey, ActionSearch, ask, 0); err != nil {
				return err
			}
			return s.notify(ctx, tx)
		})
		if _, passes := passedFor(err); passes || errors.Is(err, ErrChanged) {
			continue
		} else if err != nil {
			return begun, err
		}
		begun++
	}
	if begun > 0 {
		s.wake(ctx)
	}
	return begun, nil
}

// outNow are the keys of the episodes that are out, each once.
func (s Service) outNow(ctx context.Context, of []seasonEpisode) (keys []core.RatingKey, err error) {
	now, err := s.Store.DatabaseTime(ctx)
	if err != nil {
		return nil, err
	}
	for _, e := range of {
		if slices.Contains(keys, e.keep.TitleKey) {
			continue
		}
		if t, err := s.catalogued(ctx, e.keep.TitleKey); err == nil && !t.IsFutureRelease(now) {
			keys = append(keys, e.keep.TitleKey)
		} else if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	return keys, nil
}

// showTakes reports whether the show at key has what is found for its episodes added by
// itself.
func (s *Store) showTakes(ctx context.Context, key core.RatingKey) (bool, error) {
	k, err := s.Find(ctx, key, ScopeShow, AutoSlot)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	sh, err := s.readShow(ctx, k.ID)
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return sh.kept && !sh.left && !sh.anew && sh.policy.Auto, err
}
