package catalog

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/searchfile"
	"github.com/braedonsaunders/ether/internal/store"
)

// The file of names is kept behind the server. What that reads lies all over the database:
// a changed title is its row, its other names and everybody in it. On a slow disk a hundred
// of them are seconds, and a search beside that gets nothing.
//
// So it goes on in small steps, and none begins while somebody waits for a page or has
// searched just now. No step waits for ever: with people there all the time the file still
// comes to its end, slowly.
const (
	searchStep = 50 // titles read in a step
	// Titles written into the file together. A step that waits is one of so many before a
	// new title gets its turn.
	searchStepsAtOnce = 2
	searchQuiet       = 3 * time.Second  // since the last search
	searchStandsBack  = 30 * time.Second // at most, for each step
	searchBackPoll    = 20 * time.Millisecond

	// A new title is found only once it is in the file, so these come first and wait less.
	searchNewStandsBack = 5 * time.Second

	// A file that is being made has steps of thousands of titles that lie side by side,
	// and whoever searches has only a part until it is whole.
	searchFillStandsBack = 5 * time.Second
)

type behindSearchesKey struct{}

// standsBack is how long a step waits at most, and one with new titles.
type standsBack struct{ step, newTitles time.Duration }

// behindSearches marks the work that stands back. Whoever is waited for himself (a search
// that takes in changes, the end of the server) doesn't have it.
func behindSearches(ctx context.Context, atMost standsBack) context.Context {
	return context.WithValue(ctx, behindSearchesKey{}, atMost)
}

// letSearchesPass is called before each step.
func (c *Catalog) letSearchesPass(ctx context.Context) error {
	atMost, stands := ctx.Value(behindSearchesKey{}).(standsBack)
	if !stands {
		return ctx.Err()
	}
	for end := time.Now().Add(atMost.step); time.Now().Before(end) && c.somebodySearches(ctx); {
		c.searchFile.stoodBack = true
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(searchBackPoll):
		}
	}
	return ctx.Err()
}

// atOnce is how many titles are taken in before it is asked whether to go on (goOn).
func atOnce(ctx context.Context, most int) int {
	if _, stands := ctx.Value(behindSearchesKey{}).(standsBack); stands {
		return min(most, searchStepsAtOnce*searchStep)
	}
	return most
}

// goOn reports whether there is more to do in this look. Where people were in the way it
// ends, and the next look begins with the titles that are new by then.
func (c *Catalog) goOn() bool { return !c.searchFile.stoodBack }

func (c *Catalog) somebodySearches(ctx context.Context) bool {
	return store.SomebodyWaits(ctx, c.db) || time.Since(time.Unix(0, c.searchFile.asked.Load())) < searchQuiet
}

// seenAhead is what newTitlesFirst has looked at.
type seenAhead struct {
	until int64           // every change before this position
	since map[int64]int64 // and these behind it: the change of each title
}

// newTitlesFirst puts the titles into the file that it does not have at all, out of all that
// have changed: with thousands of them, mostly other popularities, a new one would be found
// only when its turn comes. The file's position stays, and they come again in their turn.
//
// Each change is looked at once. A title for adults, or one that is gone again, stays one
// that the file does not have, however often it is read.
func (c *Catalog) newTitlesFirst(ctx context.Context, ix *searchfile.Index) error {
	atMost, stands := ctx.Value(behindSearchesKey{}).(standsBack)
	if !stands {
		return nil // it takes in all of them at once
	}
	ctx = behindSearches(ctx, standsBack{atMost.newTitles, atMost.newTitles})
	if err := c.letSearchesPass(ctx); err != nil {
		return err
	}
	ahead := &c.searchFile.ahead
	// What comes after this position may still be missing in the list.
	position, err := (&Mirror{db: c.db}).TitleChangePosition(ctx)
	if err != nil {
		return err
	}
	rows, err := c.db.QueryContext(ctx, `SELECT key,seq FROM `+titleChangesTable+` WHERE seq>=? ORDER BY seq LIMIT ?`,
		max(ix.State().Applied, ahead.until), searchSeenMost)
	if err != nil {
		return err
	}
	changes, err := scanSearchChanges(rows)
	if err != nil {
		return err
	}
	if len(changes) == searchSeenMost {
		position = min(position, changes[len(changes)-1].position)
	}
	s := ix.Snapshot()
	changes = slices.DeleteFunc(changes, func(change searchChange) bool {
		ord, known := s.Find(change.key)
		return known && s.Kind(ord) != searchfile.Hidden || ahead.since[change.key] == change.position
	})
	if ahead.since == nil {
		ahead.since = map[int64]int64{}
	}
	// The first step has waited with the list.
	first := context.WithValue(ctx, behindSearchesKey{}, nil)
	for step := range slices.Chunk(changes, searchStep) {
		keys := make([]int64, len(step))
		for i, change := range step {
			keys[i] = change.key
		}
		if err := c.applySearchChanges(first, ix, keys, ix.State().Applied); err != nil {
			return err
		}
		for _, change := range step {
			ahead.since[change.key] = change.position
		}
		first = ctx
	}
	ahead.until = position
	maps.DeleteFunc(ahead.since, func(_, at int64) bool { return at < position })
	return nil
}
