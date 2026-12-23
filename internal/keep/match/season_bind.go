package match

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/vault"
)

// Filled is what BindEpisodes says of an episode.
type Filled string

const (
	FilledBound   Filled = "bound"
	FilledAbsent  Filled = "absent"  // every item was read, and none has a file for it
	FilledUnclear Filled = "unclear" // nobody can tell now: an item, a record or a fact could not be read
	FilledSkipped Filled = "skipped" // it may not have the torrent, or nothing may be bound to it (now)
	FilledUseless Filled = "useless" // the torrent is dead, has one episode only, or numbers the show as it was before: for nobody, and for good
)

// BindEpisodes binds episodes of a kept show (its keep, and theirs), keep.BindMost
// at most, to the torrent content, which Keep holds: for another of them, or for
// none yet, after the job that got it found no file for its own. Each gets its
// own file, by the proof the season's job goes by (anotherShow). It searches for
// nothing and lists no account, reads each item once and binds all in one
// transaction. After an error nothing is bound; it can be called again.
func (s Sources) BindEpisodes(ctx context.Context, show int64, content string, keeps []int64) (map[int64]Filled, error) {
	keeps = slices.Compact(slices.Sorted(slices.Values(keeps)))
	out := map[int64]Filled{}
	for _, id := range keeps {
		out[id] = FilledSkipped
	}
	p := s.newPass()
	if p.invalid || p.RankHeld == nil || p.Episodes == nil {
		return out, errors.New("keep: incomplete matcher sources")
	}
	if len(keeps) > keep.BindMost {
		return out, fmt.Errorf("keep: more than %d episodes at once", keep.BindMost)
	}
	if core.ExplicitPlay(ctx) {
		return out, core.ErrSourceUnavailable
	}
	ctx, stop := context.WithTimeout(core.WithIndexerPurpose(core.WithKeptBackground(ctx), core.IndexerPurposeKeep), stepTime)
	defer stop()
	kept, err := p.Store.Get(ctx, show)
	if err != nil {
		return out, err
	}
	vacant, err := p.Store.Vacancies(ctx, keeps)
	if err != nil || len(vacant) == 0 {
		return out, err
	}
	held, loose, not, err := p.heldPack(ctx, kept.TitleKey, content)
	if err != nil {
		return out, err
	}
	if not != "" {
		for id := range vacant {
			out[id] = not
		}
		return out, nil
	}
	now, err := p.Store.DatabaseTime(ctx)
	if err != nil {
		return out, err
	}
	// Each episode still without a file, with the torrent as it was ranked for it.
	type want struct {
		vacancy keep.Vacancy
		title   *core.Title
		row     core.Release
	}
	var open []want
	for _, id := range keeps {
		v, ok := vacant[id]
		if !ok {
			continue
		}
		t, untitled := p.title(ctx, v.TitleKey)
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		if t == nil {
			if untitled.Err != nil {
				out[id] = FilledUnclear
			}
			continue
		}
		if t.IsFutureRelease(now) || v.About.Other(keep.StoryOf(t)) {
			continue
		}
		rows, err := p.RankHeld(ctx, t, v.Profile, []core.Release{held})
		if err != nil {
			out[id] = FilledUnclear
		} else if len(rows) > 0 {
			open = append(open, want{v, t, rows[0]})
		}
	}
	if len(open) == 0 {
		return out, ctx.Err()
	}
	if err := p.load(ctx, now); err != nil {
		return out, err
	}
	type found struct {
		want
		decision
	}
	type taken struct {
		heldItem
		with []*found
	}
	var items []taken
	read, there := false, map[int64]bool{}
	partly, unread := p.heldItems(debrid.WithKeepRequests(ctx, maxDetails), held, func(it heldItem) func() bool {
		read = true
		var here []*found
		var rest []want
		for _, w := range open {
			f := &found{want: w}
			if f.addItem(w.title, w.row, it.on, it.id, it.files, now, keep.Marked{}) && !anotherShow(f.binding.FilePath, w.title, w.row, it.files) {
				here, there[w.vacancy.KeepID] = append(here, f), true
			} else {
				rest = append(rest, w)
			}
		}
		if len(here) == 0 {
			return nil
		}
		return func() bool {
			items, open = append(items, taken{it, here}), rest
			return len(open) == 0
		}
	})
	for _, w := range open {
		if out[w.vacancy.KeepID] = FilledUnclear; read && !partly && unread == nil && !there[w.vacancy.KeepID] {
			out[w.vacancy.KeepID] = FilledAbsent
		}
	}
	// The record has to stay until the bindings name it. It is described once for
	// each item, and read again once for all the files it has to have.
	key := vault.TorrentKey(content)
	defer vault.Hold(p.Vault, string(key))()
	rec, err := p.Vault.Get(ctx, key)
	if err != nil {
		rec = nil // describe writes it anew, or says why not
	}
	var fills []keep.Fill
	var files []*keep.Binding
	var record decision
	for _, it := range items {
		for _, f := range it.with {
			out[f.vacancy.KeepID] = FilledUnclear
		}
		// One the record does not list, if there is one: it lists all then.
		f := it.with[max(0, slices.IndexFunc(it.with, func(f *found) bool { return !f.binding.CoveredBy(rec, key) }))]
		d := decision{binding: f.binding}
		err := p.describe(ctx, &d, held, it.files, now)
		if errors.Is(err, vault.ErrDead) {
			for id, was := range out {
				if was == FilledUnclear || was == FilledAbsent {
					out[id] = FilledUseless
				}
			}
			return out, nil
		}
		if err != nil {
			continue
		}
		record = d
		for _, f := range it.with {
			f.binding.ReleaseID = f.row.ID
			title, row := f.title.Key, f.row
			fills = append(fills, keep.Fill{Vacancy: f.vacancy, Binding: f.binding, Route: f.routes[0],
				Allowed: func() bool { return p.Bars == nil || !p.Bars(title, row) }})
		}
	}
	for i := range fills {
		files = append(files, &fills[i].Binding)
	}
	if err := ctx.Err(); err != nil || len(fills) == 0 {
		return out, err
	}
	if !keep.VerifyTorrent(ctx, p.Vault, key, files...) || !p.privacyHolds(ctx, record) {
		return out, nil
	}
	if loose {
		// Nothing else keeps the items from being removed.
		for _, it := range items {
			if started, err := p.RemovalStarted(ctx, it.on.CredentialFP, it.id, content); err != nil || started {
				return out, err
			}
		}
	}
	bound, err := p.Store.BindHeld(ctx, show, content, loose, fills, record.publicationCheck(p.accounts))
	if err != nil {
		return out, err
	}
	for _, f := range fills {
		out[f.KeepID] = FilledSkipped // it changed meanwhile
	}
	for _, id := range bound {
		out[id] = FilledBound
	}
	return out, nil
}

// heldPack is the torrent content as Keep holds it, or why none of the show's
// episodes gets a file of it. loose: no title is bound to it.
func (p *pass) heldPack(ctx context.Context, show core.RatingKey, content string) (r core.Release, loose bool, not Filled, err error) {
	h, bound, loose, err := p.Store.TorrentHold(ctx, content)
	if errors.Is(err, keep.ErrNotFound) || err == nil && h.VaultKey == "" {
		return r, loose, FilledUnclear, nil
	}
	if err != nil {
		return r, loose, "", err
	}
	if !bound && !loose {
		return r, loose, FilledSkipped, nil // picked by hand, for its title alone
	}
	if !severalEpisodes(h.Name) {
		return r, loose, FilledUseless, nil
	}
	episodes, err := p.Episodes(ctx, show)
	if err != nil {
		return r, loose, "", err
	}
	otherwise, err := p.numberedOtherwise(ctx, episodes)
	if err != nil {
		return r, loose, "", err
	}
	if otherwise[h.VaultKey] {
		return r, loose, FilledUseless, nil
	}
	r, err = p.recorded(ctx, h)
	switch {
	case errors.Is(err, vault.ErrNotFound):
		return r, loose, FilledUnclear, nil
	case errors.Is(err, vault.ErrDead):
		return r, loose, FilledUseless, nil
	}
	return r, loose, "", err
}
