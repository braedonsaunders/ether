package match

import (
	"context"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

// A repair puts back the torrent a title has lost its last copy of
// (keep.Job.Repairs). It goes the way of every other job, from the look at what
// the accounts have to the add, with the one release its record names, and
// searches for nothing.

// lostRelease is that release, in place of a search: none if a block, a pin or a
// limit of the title's profile keeps it from the title now. Dead content is
// refused before an add (try).
func (p *pass) lostRelease(ctx context.Context, t *core.Title, profile string) ([]core.Release, error) {
	rel := p.repair.release()
	if p.Bars != nil && p.Bars(t.Key, rel) {
		return nil, nil
	}
	if ok, err := p.withinLimits(t, profile, rel); err != nil || !ok {
		return nil, err
	}
	_, c, err := p.known(ctx, rel.InfoHash, rel.ID)
	if err != nil {
		return nil, err
	}
	rel.Private = rel.Private || c.Private
	return []core.Release{rel}, nil
}

// withinLimits asks whether the title's profile still takes rel. The record of a
// repair does not say that a torrent is a pack, so an episode goes by the size of
// its own file.
func (p *pass) withinLimits(t *core.Title, profile string, rel core.Release) (bool, error) {
	if p.WithinLimits == nil {
		return true, nil
	}
	if p.repairs && t.Type == core.TypeEpisode {
		rel.Size = p.repair.FileSize
	}
	return p.WithinLimits(t, profile, rel)
}

// recallLost has the lost item asked for once more, by its id. Keep's records
// name it as gone, and no list shows it.
func (p *pass) recallLost(ctx context.Context, hash string) error {
	account := p.repair.Account
	item, err := p.Store.LostItem(ctx, p.job.KeepID, account)
	if err != nil || item == "" {
		return err
	}
	if p.recalled == nil {
		p.recalled = map[string]map[string][]string{}
	}
	if p.recalled[account] == nil {
		p.recalled[account] = map[string][]string{}
	}
	p.recalled[account][hash] = append(p.recalled[account][hash], item)
	return nil
}

// boundAs says how the title comes to the copy d of rel. One that is put back is
// again what it was: a person's pick stays one, and the file goes by the number
// it was chosen by.
func (p *pass) boundAs(d *decision, rel core.Release, picked bool) {
	switch {
	case p.repairs:
		d.binding.BoundBy = p.repair.By
		d.binding.Story = chosenBy(d.binding.Story, rel.Target)
	case picked:
		d.binding.BoundBy = keep.BoundByPick
	}
}

// asBound is an item's files for the title of the job, without those that others
// of the torrent have lost and that are of another size now: they stay lost.
func (p *pass) asBound(ctx context.Context, hash string, files []debrid.KeepFile) ([]debrid.KeepFile, error) {
	if p.anyLost == nil {
		any, err := p.Store.AnyLost(ctx)
		if err != nil {
			return files, err
		}
		p.anyLost = &any
	}
	if !*p.anyLost {
		return files, nil
	}
	lost, err := p.Store.LostFiles(ctx, hash, p.job.KeepID)
	if err != nil || len(lost) == 0 {
		return files, err
	}
	files = slices.Clone(files)
	for i, f := range files {
		if slices.ContainsFunc(lost, func(b keep.BoundFile) bool { return b.Path == f.Path && b.Size != f.Size }) {
			files[i].Selected = false
		}
	}
	return files, nil
}
