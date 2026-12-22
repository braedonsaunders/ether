package debrid

import (
	"cmp"
	"context"
	"slices"
)

// One torrent can be on an account more than once. There are two ways to
// remove items:
//   - RemoveConfirmed, for items nobody wants: every copy may go, the last
//     one only with the caller's word. The page says where that is needed
//     (LastCopies).
//   - RemoveDuplicate, for spare copies: one copy always stays. The server
//     decides which, again for every removal.

// CleanupCopies is a torrent the account holds more than once.
type CleanupCopies struct {
	Hash  string
	Rows  []int // of the preview, in its order
	Stays int   // the row that stays; RemoveDuplicate refuses it
}

// Duplicates lists the torrents the account still holds more than once, as
// far as this preview knows.
func (p *CleanupPreview) Duplicates() []CleanupCopies {
	var out []CleanupCopies
	at := map[string]int{}
	for i, row := range p.reading.Rows {
		if p.wentAway(i) || row.Kind != ObservedTorrent {
			continue
		}
		n, ok := at[row.Hash]
		if !ok {
			n = len(out)
			at[row.Hash], out = n, append(out, CleanupCopies{Hash: row.Hash})
		}
		out[n].Rows = append(out[n].Rows, i)
	}
	out = slices.DeleteFunc(out, func(c CleanupCopies) bool { return len(c.Rows) < 2 })
	for i, c := range out {
		out[i].Stays = p.byStaying(c.Rows, func(row int) bool { return slices.Contains(p.uses[row].Reasons, CleanupKept) })[0]
	}
	return out
}

// LastCopies says which of the chosen rows need the owner's word that the
// last copy may go (RemoveConfirmed), when they are removed in this order:
// those after which no copy is left that standsIn for them.
func (p *CleanupPreview) LastCopies(chosen []int) []int {
	type copies struct{ all, finished int }
	left := map[string]copies{}
	count := func(i, n int) copies {
		row := p.reading.Rows[i]
		c := left[row.Hash]
		if c.all += n; row.State == ObservedFinished {
			c.finished += n
		}
		left[row.Hash] = c
		return c
	}
	for i, row := range p.reading.Rows {
		if row.Kind == ObservedTorrent && !p.wentAway(i) {
			count(i, 1)
		}
	}
	seen := map[int]bool{}
	var out []int
	for _, i := range chosen {
		if i < 0 || i >= len(p.reading.Rows) || seen[i] || p.wentAway(i) || p.reading.Rows[i].Kind != ObservedTorrent {
			continue
		}
		seen[i] = true
		if c := count(i, -1); c.all == 0 || c.finished == 0 && p.reading.Rows[i].State == ObservedFinished {
			out = append(out, i)
		}
	}
	slices.Sort(out)
	return out
}

// standsIn reports that copy other makes row more than the last one: a
// finished copy is only made up for by another finished one.
func (p *CleanupPreview) standsIn(other, row int) bool {
	return other != row && (p.reading.Rows[other].State == ObservedFinished || p.reading.Rows[row].State != ObservedFinished)
}

func (p *CleanupPreview) wentAway(row int) bool {
	switch p.result(row).Outcome {
	case CleanupRemoved, CleanupGone, CleanupUnclear:
		return true
	}
	return false
}

// byStaying orders copies of one torrent: the one that stays is the one
// Keep points to, else a finished one, else the oldest.
func (p *CleanupPreview) byStaying(rows []int, kept func(row int) bool) []int {
	no := func(b bool) int {
		if b {
			return 0
		}
		return 1
	}
	rows = slices.Clone(rows)
	slices.SortStableFunc(rows, func(a, b int) int {
		x, y := p.reading.Rows[a], p.reading.Rows[b]
		at, bt := p.reading.Display[x].Added, p.reading.Display[y].Added
		return cmp.Or(cmp.Compare(no(kept(a)), no(kept(b))),
			cmp.Compare(no(x.State == ObservedFinished), no(y.State == ObservedFinished)),
			cmp.Compare(no(at.Unix() > 0), no(bt.Unix() > 0)), at.Compare(bt),
			cmp.Compare(x.ID, y.ID)) // the same one in every listing's order
	})
	return rows
}

// copies lists the rows of row's torrent that are still on the account as
// far as this preview knows, itself included.
func (p *CleanupPreview) copies(row int) (rows []int) {
	for i, item := range p.reading.Rows {
		if item.Kind == ObservedTorrent && item.Hash == p.reading.Rows[row].Hash && !p.wentAway(i) {
			rows = append(rows, i)
		}
	}
	return rows
}

// spare reports that row is not the copy that stays, and that the one that
// stays is on the account now, as it was shown. Keep and the provider are
// asked again: a copy that has gone, or is another item by now, is passed
// over for the next. An error says that nothing is known.
func (p *CleanupPreview) spare(ctx context.Context, e *entry, row int) (bool, error) {
	rows := p.copies(row)
	items := make([]ObservedItem, len(rows))
	for i, at := range rows {
		items[i] = p.reading.Rows[at]
	}
	held, err := p.service.cleanupKept(ctx, e, items, p.sources, newClaimID())
	if err != nil {
		return false, err
	}
	for _, i := range p.byStaying(rows, func(row int) bool { return held[slices.Index(rows, row)] == CleanupKept }) {
		if i == row {
			return false, nil
		}
		if there, err := p.there(ctx, e, i); there || err != nil {
			return there, err
		}
	}
	return false, nil
}

// lastCopy reports that this preview showed more than one copy of row's
// torrent and none is left that standsIn for row. The other copies are read now: another
// preview may have removed them.
func (p *CleanupPreview) lastCopy(ctx context.Context, e *entry, row int) (bool, error) {
	shown := 0
	for _, item := range p.reading.Rows {
		if item.Kind == ObservedTorrent && item.Hash == p.reading.Rows[row].Hash {
			shown++
		}
	}
	if shown < 2 {
		return false, nil
	}
	for _, i := range p.copies(row) {
		if !p.standsIn(i, row) {
			continue
		}
		if there, err := p.there(ctx, e, i); there || err != nil {
			return false, err
		}
	}
	return true, nil
}

// there reads a row by its id: it is on the account as the preview showed
// it.
func (p *CleanupPreview) there(ctx context.Context, e *entry, row int) (bool, error) {
	item := p.reading.Rows[row]
	got := keepLookupWhole(ctx, e.p, item.Kind, item.ID)
	if got.Err != nil {
		return false, got.Err
	}
	switch got.Answer {
	case KeepGone:
		p.mu.Lock()
		if p.results[row].Outcome == "" {
			p.results[row] = CleanupResult{Outcome: CleanupGone}
		}
		p.mu.Unlock()
		return false, nil
	case KeepPresent:
		return got.Hash == item.Hash && got.State == item.State && got.added.sameAdded(p.reading.Display[item]), nil
	}
	return false, errKeepLookupAnswer
}
