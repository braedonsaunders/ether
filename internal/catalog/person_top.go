package catalog

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A person's best known titles. The credits are read by the person's own range of an
// index, and the order comes from the popularity every page has (catalog_rank), which
// is built once a day. It is kept in memory, because the busiest person's titles lie on
// 250 pages of that table: 1.7 s from a cold slow disk. A copy of the popularity beside
// every credit was 135 MB and wrote 77 KB for each one that changed.

// popularityUnused is how long the popularity stays in memory after the last person.
const popularityUnused = time.Hour

// popularityOrder is catalog_rank in memory, 12 bytes a title.
type popularityOrder struct {
	version string
	loaded  time.Time
	types   map[core.MediaType]*popularityList
}

type popularityList struct {
	keys  []int64 // ascending
	score []float32
}

// adultScore marks a title that no person's page lists.
const adultScore = -1

func (o *popularityOrder) of(key core.RatingKey) (typ core.MediaType, score float32, ok bool) {
	for typ, list := range o.types {
		if i, found := slices.BinarySearch(list.keys, int64(key)); found {
			return typ, list.score[i], true
		}
	}
	return "", 0, false
}

type popularityMemory struct {
	mu      sync.Mutex
	order   *popularityOrder
	reading *popularityReading
	forget  *time.Timer
}

// popularityReading is one reading that everybody who needs it waits for.
type popularityReading struct {
	done  chan struct{} // closed when order and err are set
	order *popularityOrder
	err   error
}

// close lets go of the popularity and of the timer that would.
func (m *popularityMemory) close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.order = nil
	if m.forget != nil {
		m.forget.Stop()
	}
}

// popularity returns the daily popularity, read from the database when it is not in
// memory, when a new one has been built, or, with stale, when it is an older one. The
// reading belongs to the server: who leaves neither ends it nor waits for it.
func (c *Catalog) popularity(ctx context.Context, stale time.Duration) (*popularityOrder, error) {
	m := &c.personPopularity
	for {
		version, err := c.popularityVersion(ctx)
		if err != nil {
			return nil, err
		}
		m.mu.Lock()
		if m.order != nil && m.order.version == version && (stale == 0 || c.now().Sub(m.order.loaded) < stale) {
			defer m.mu.Unlock()
			m.keep()
			return m.order, nil
		}
		reading := m.reading
		if reading == nil {
			if !c.beginBackground() {
				m.mu.Unlock()
				return nil, context.Canceled // the server stops
			}
			reading = &popularityReading{done: make(chan struct{})}
			m.reading = reading
			go c.readPopularityOnce(ctx, reading)
		}
		m.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-reading.done:
		}
		if reading.err != nil {
			return nil, reading.err
		}
		if reading.order.version == version {
			return reading.order, nil // however long it took
		}
	}
}

// keep lets the popularity stay for a while after its last use. The lock is held.
func (m *popularityMemory) keep() {
	if m.forget != nil {
		m.forget.Reset(popularityUnused)
		return
	}
	m.forget = time.AfterFunc(popularityUnused, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.order = nil
	})
}

// popularityVersion names the daily popularity that is built.
func (c *Catalog) popularityVersion(ctx context.Context) (version string, err error) {
	err = c.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(CASE WHEN k='rank_side' THEN v END),'') || '/' || COALESCE(MAX(CASE WHEN k='rank_built' THEN v END),'')
		FROM catalog_meta WHERE k IN ('rank_side','rank_built')`).Scan(&version)
	return version, err
}

func (c *Catalog) readPopularityOnce(ctx context.Context, reading *popularityReading) {
	defer c.background.Done()
	ctx, stop := c.publicationLifecycleContext(ctx)
	defer stop()
	loaded := c.now()
	version, err := c.popularityVersion(ctx)
	if err == nil {
		reading.order, err = c.readPopularity(ctx)
	}
	reading.err = err
	m := &c.personPopularity
	m.mu.Lock()
	defer m.mu.Unlock()
	if err == nil {
		reading.order.version, reading.order.loaded = version, loaded
		m.order = reading.order
		m.keep()
	}
	m.reading = nil
	close(reading.done)
}

// readPopularity reads catalog_rank whole. Without an order SQLite takes the smallest
// index that has these columns, which lies in one piece as the daily build wrote it.
func (c *Catalog) readPopularity(ctx context.Context) (*popularityOrder, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT key,type,adult,CAST(-rk AS DOUBLE PRECISION) FROM catalog_rank`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	read := map[string][]personTitle{}
	for rows.Next() {
		var key, adult int64
		var typ string
		var score float64
		if err := rows.Scan(&key, &typ, &adult, &score); err != nil {
			return nil, err
		}
		if adult != 0 {
			score = adultScore
		}
		read[typ] = append(read[typ], personTitle{core.RatingKey(key), float32(score)})
	}
	order := &popularityOrder{types: map[core.MediaType]*popularityList{}}
	for typ, titles := range read {
		slices.SortFunc(titles, func(a, b personTitle) int { return cmp.Compare(a.key, b.key) })
		list := &popularityList{keys: make([]int64, len(titles)), score: make([]float32, len(titles))}
		for i, title := range titles {
			list.keys[i], list.score[i] = int64(title.key), title.score
		}
		order.types[core.MediaType(typ)] = list
	}
	return order, rows.Err()
}

// personTitle is a title that credits a person.
type personTitle struct {
	key   core.RatingKey
	score float32
}

// popularityStale is how old the popularity in memory may be when many of a person's
// titles are not in it: a new server gets all its titles after the first person is
// opened.
const (
	popularityStale   = time.Minute
	popularityUnknown = 32
)

// personTopTitles returns each person's most popular credited titles of types, at most
// limit, in the order of the daily popularity and then by key. Titles opened on demand
// (not browsable) are among them.
func (c *Catalog) personTopTitles(ctx context.Context, persons []int64, types []core.MediaType, limit int) (map[int64][]personTitle, error) {
	credited, err := c.personCreditedKeys(ctx, persons)
	if err != nil || len(credited) == 0 {
		return nil, err
	}
	order, err := c.popularity(ctx, 0)
	if err != nil {
		return nil, err
	}
	out := make(map[int64][]personTitle, len(credited))
	for retried := false; ; retried = true {
		unknown := map[core.RatingKey]bool{}
		clear(out)
		rest := map[int64][]core.RatingKey{}
		for person, keys := range credited {
			for _, key := range keys {
				typ, score, ok := order.of(key)
				switch {
				case ok && score != adultScore && slices.Contains(types, typ):
					out[person] = append(out[person], personTitle{key, score})
				case !ok && creditedAs(key, types):
					rest[person] = append(rest[person], key)
				}
			}
			for _, key := range rest[person] {
				// Seasons and episodes have no popularity: they come last, and are
				// read only for a person with too few films and series.
				if kind := key.Kind(); kind != core.KindSeason && kind != core.KindEpisode || len(out[person]) < limit {
					unknown[key] = true
				}
			}
		}
		if !retried && len(unknown) > popularityUnknown {
			if order, err = c.popularity(ctx, popularityStale); err != nil {
				return nil, err
			}
			continue
		}
		found, err := c.titlePopularity(ctx, unknown, types)
		if err != nil {
			return nil, err
		}
		for person, keys := range rest {
			for _, key := range keys {
				if score, ok := found[key]; ok {
					out[person] = append(out[person], personTitle{key, score})
				}
			}
		}
		break
	}
	for person, titles := range out {
		slices.SortFunc(titles, func(a, b personTitle) int {
			return cmp.Or(cmp.Compare(b.score, a.score), cmp.Compare(a.key, b.key))
		})
		out[person] = slices.Clip(titles[:min(len(titles), limit)])
	}
	return out, nil
}

// creditedAs reports whether key can be a title of types, from the key alone.
func creditedAs(key core.RatingKey, types []core.MediaType) bool {
	switch key.Kind() {
	case core.KindMovie:
		return slices.Contains(types, core.TypeMovie)
	case core.KindShow:
		return slices.Contains(types, core.TypeShow)
	case core.KindSeason:
		return slices.Contains(types, core.TypeSeason)
	case core.KindEpisode:
		return slices.Contains(types, core.TypeEpisode)
	}
	return true
}

// personCreditedKeys reads the keys of all titles that credit each person.
func (c *Catalog) personCreditedKeys(ctx context.Context, persons []int64) (map[int64][]core.RatingKey, error) {
	wanted, arg := store.IntegerKeyRows(store.DialectOf(c.db), persons)
	// The list drives on both engines, one range of the index for each person.
	query := `WITH wanted(person) AS (` + wanted + `) SELECT w.person,cr.key FROM wanted w CROSS JOIN catalog_credits cr
		WHERE cr.person_tmdb=w.person AND ` + searchWithoutAlias("cr.key")
	if store.DialectOf(c.db) == store.Postgres {
		query = `WITH wanted(person) AS (` + wanted + `) SELECT w.person,cr.key FROM wanted w CROSS JOIN LATERAL (
			SELECT key FROM catalog_credits WHERE person_tmdb=w.person OFFSET 0) cr WHERE ` + searchWithoutAlias("cr.key")
	}
	rows, err := store.QueryRead(ctx, c.db, query, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64][]core.RatingKey{}
	for rows.Next() {
		var person, key int64
		if err := rows.Scan(&person, &key); err != nil {
			return nil, err
		}
		out[person] = append(out[person], core.RatingKey(key))
	}
	for person, keys := range out { // once for each role
		slices.Sort(keys)
		out[person] = slices.Compact(keys)
	}
	return out, rows.Err()
}

// titlePopularity reads titles that the daily popularity doesn't have.
func (c *Catalog) titlePopularity(ctx context.Context, keys map[core.RatingKey]bool, types []core.MediaType) (map[core.RatingKey]float32, error) {
	out := map[core.RatingKey]float32{}
	if len(keys) == 0 {
		return out, nil
	}
	list := make([]core.RatingKey, 0, len(keys))
	for key := range keys {
		list = append(list, key)
	}
	slices.Sort(list)
	wanted, arg := store.IntegerKeyRows(store.DialectOf(c.db), list)
	query := `WITH wanted(id) AS (` + wanted + `) SELECT t.key,t.type,t.popularity FROM wanted w CROSS JOIN catalog_titles t WHERE t.key=w.id AND t.adult=0`
	if store.DialectOf(c.db) == store.Postgres {
		query = `WITH wanted(id) AS (` + wanted + `) SELECT t.key,t.type,t.popularity FROM wanted w CROSS JOIN LATERAL (
			SELECT key,type,popularity,adult FROM catalog_titles WHERE key=w.id OFFSET 0) t WHERE t.adult=0`
	}
	rows, err := store.QueryRead(ctx, c.db, query, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key int64
		var typ string
		var popularity float64
		if err := rows.Scan(&key, &typ, &popularity); err != nil {
			return nil, err
		}
		if slices.Contains(types, core.MediaType(typ)) {
			out[core.RatingKey(key)] = float32(popularity)
		}
	}
	return out, rows.Err()
}
