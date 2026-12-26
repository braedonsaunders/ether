package catalog

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lru"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	// otherTitlesKept is for how many names of releases it is remembered which series
	// have them as another title, and otherTitlesTTL for how long. A feed brings the
	// same names again with every poll, most of them of series nobody has.
	otherTitlesKept = 4096
	otherTitlesTTL  = time.Hour
	// otherTitlesNew is how many new titles are compared with the remembered names.
	// After more of them everything is asked for again.
	otherTitlesNew = 500
)

// otherTitles remembers the answers of showsByAlternativeTitle. What it looks through
// grows with the library, and most names have no answer at all.
type otherTitles struct {
	mu    sync.Mutex
	last  int64 // the newest stored title that the names were compared with
	names *lru.Cache[string, otherTitleShows]
}

type otherTitleShows struct {
	shows []core.Title
	part  string // of the name; no title without it can be an answer
	until time.Time
}

func newOtherTitles() *otherTitles {
	return &otherTitles{names: lru.New(lru.Options[string, otherTitleShows]{MaxEntries: otherTitlesKept})}
}

// known returns what is remembered for a name, and the newest stored title at this
// moment: an answer read after it can be remembered with it. PostgreSQL doesn't number
// its rows, so nothing is remembered there.
func (o *otherTitles) known(ctx context.Context, c *Catalog, name string) (shows []core.Title, ok bool, last int64, err error) {
	if store.DialectOf(c.db) == store.Postgres {
		return nil, false, 0, nil
	}
	if err := c.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(rowid),0) FROM catalog_alt_titles`).Scan(&last); err != nil {
		return nil, false, 0, err
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if last != o.last {
		if err := o.compareNew(ctx, c, last); err != nil {
			return nil, false, 0, err
		}
	}
	found, ok := o.names.Get(name)
	if !ok || !c.now().Before(found.until) {
		return nil, false, last, nil
	}
	return found.shows, true, last, nil
}

// compareNew forgets the names that a title stored since then can be an answer to.
func (o *otherTitles) compareNew(ctx context.Context, c *Catalog, last int64) error {
	if last < o.last || o.names.Len() == 0 {
		o.names.Clear()
		o.last = last
		return nil
	}
	rows, err := c.db.QueryContext(ctx, `SELECT title FROM catalog_alt_titles WHERE rowid>? AND rowid<=? LIMIT ?`, o.last, last, otherTitlesNew+1)
	if err != nil {
		return err
	}
	defer rows.Close()
	var titles []string
	for rows.Next() {
		var title string
		if err := rows.Scan(&title); err != nil {
			return err
		}
		titles = append(titles, strings.ToLower(title))
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if o.last = last; len(titles) > otherTitlesNew {
		o.names.Clear()
		return nil
	}
	all := strings.Join(titles, "\n")
	o.names.RemoveFunc(func(_ string, known otherTitleShows) bool { return strings.Contains(all, known.part) })
	return nil
}

func (o *otherTitles) remember(c *Catalog, name, part string, shows []core.Title, last int64) {
	if last == 0 || part == "" {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if last == o.last {
		o.names.Add(name, otherTitleShows{shows: shows, part: part, until: c.now().Add(otherTitlesTTL)})
	}
}
