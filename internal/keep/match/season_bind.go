package match

import (
	"context"
	"errors"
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
	FilledAbsent  Filled = "absent"  // no selected file of the torrent is this episode's by its name
	FilledUnclear Filled = "unclear" // nobody can tell now: an item, a record or a fact could not be read
	FilledSkipped Filled = "skipped" // it may not have the torrent, or nothing may be bound to it (now)
)

// BindEpisodes binds episodes of a kept show (its keep, and theirs) to the
// torrent content, which another of its episodes holds: each to its own file, by
// the choice and the proofs an episode's job goes by (heldCopy). It searches for
// nothing and lists no account, and reads each item once for all of them. After
// an error the answers are as far as it came; it can be called again.
func (s Sources) BindEpisodes(ctx context.Context, show int64, content string, keeps []int64) (map[int64]Filled, error) {
	out := map[int64]Filled{}
	for _, id := range keeps {
		out[id] = FilledSkipped
	}
	p := s.newPass()
	if p.invalid || p.RankHeld == nil || p.Episodes == nil {
		return out, errors.New("keep: incomplete matcher sources")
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
	held, err := p.heldBy(ctx, kept.TitleKey)
	if err != nil {
		return out, err
	}
	i := slices.IndexFunc(held, func(r core.Release) bool { return r.TorrentInfoHash() == content })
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
	for _, id := range slices.Compact(slices.Sorted(slices.Values(keeps))) {
		v, ok := vacant[id]
		if !ok {
			continue
		}
		if i < 0 {
			out[id] = FilledUnclear // it is not held any more, or its names say nothing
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
		rows, err := p.RankHeld(ctx, t, v.Profile, held[i:i+1])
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
		files []debrid.KeepFile
	}
	var with []found
	read, there := false, map[int64]bool{}
	unread := p.heldItems(debrid.WithKeepRequests(ctx, maxDetails), held[i], func(it heldItem) func() bool {
		read = true
		var here []found
		var rest []want
		for _, w := range open {
			if d, ok := it.fileFor(w.title, w.row, now, keep.Marked{}); ok {
				here, there[w.vacancy.KeepID] = append(here, found{w, d, it.files}), true
			} else {
				rest = append(rest, w)
			}
		}
		if len(here) == 0 {
			return nil
		}
		return func() bool {
			with, open = append(with, here...), rest
			return len(open) == 0
		}
	})
	for _, w := range open {
		if out[w.vacancy.KeepID] = FilledUnclear; read && unread == nil && !there[w.vacancy.KeepID] {
			out[w.vacancy.KeepID] = FilledAbsent
		}
	}
	// The record has to stay until the bindings name it.
	defer vault.Hold(p.Vault, string(vault.TorrentKey(content)))()
	described := with[:0]
	for _, f := range with {
		out[f.vacancy.KeepID] = FilledUnclear
		if p.describe(ctx, &f.decision, f.row, f.files, now) == nil {
			described = append(described, f)
		}
	}
	var fills []keep.Fill
	var checks []func() error
	for _, f := range described {
		if !p.verified(ctx, &f.decision) {
			continue
		}
		f.binding.ReleaseID = f.hold.ReleaseID
		fills = append(fills, keep.Fill{Vacancy: f.vacancy, Binding: f.binding, Route: f.routes[0]})
		checks = append(checks, f.publicationCheck(p.accounts))
	}
	if err := ctx.Err(); err != nil || len(fills) == 0 {
		return out, err
	}
	bound, err := p.Store.BindHeld(ctx, show, content, fills, func() error {
		for _, check := range checks {
			if err := check(); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		for _, f := range fills {
			out[f.KeepID] = FilledSkipped // it changed meanwhile
		}
	}
	for _, id := range bound {
		out[id] = FilledBound
	}
	return out, err
}
