package searchfile

import (
	"context"
	"database/sql/driver"
	"encoding/binary"
	"fmt"
	"slices"
	"strings"
	"sync"

	"modernc.org/sqlite"
)

// Token is text as one term of an expression, or as the beginning of one.
func Token(text string, beginning bool) string {
	out := `"` + strings.ReplaceAll(text, `"`, `""`) + `"`
	if beginning {
		out += "*"
	}
	return out
}

// Any joins expressions of which one must hold, All those that all must.
func Any(expressions ...string) string { return joined(expressions, " OR ") }
func All(expressions ...string) string { return joined(expressions, " AND ") }

func joined(expressions []string, word string) string {
	if len(expressions) == 1 {
		return expressions[0]
	}
	return "(" + strings.Join(expressions, word) + ")"
}

// Without is a and not b.
func Without(a, b string) string { return "(" + a + " NOT " + b + ")" }

// keyCollector is the aggregate search_keys(rowid): the keys of the rows, as
// one blob. A row of its own for each of half a million names would take
// several times as long.
type keyCollector struct {
	out  []byte
	last int64
}

func (c *keyCollector) Step(_ *sqlite.FunctionContext, args []driver.Value) error {
	row, _ := args[0].(int64)
	key := row >> 5 // slots, also of a negative one
	if len(c.out) == 0 || key != c.last {
		c.out = binary.LittleEndian.AppendUint64(c.out, uint64(key))
		c.last = key
	}
	return nil
}
func (c *keyCollector) WindowInverse(*sqlite.FunctionContext, []driver.Value) error { return nil }
func (c *keyCollector) WindowValue(*sqlite.FunctionContext) (driver.Value, error)   { return c.out, nil }
func (c *keyCollector) Final(*sqlite.FunctionContext)                               {}

func init() {
	sqlite.MustRegisterFunction("search_keys", &sqlite.FunctionImpl{NArgs: 1, Deterministic: true,
		MakeAggregate: func(sqlite.FunctionContext) (sqlite.AggregateFunction, error) { return &keyCollector{}, nil }})
}

// matchKeys returns the keys that have a document for the expression, in order.
func (ix *Index) matchKeys(ctx context.Context, expression, where string) ([]int64, error) {
	conn, err := ix.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	var raw []byte
	if err := conn.QueryRowContext(ctx, "SELECT search_keys(rowid) FROM names WHERE names MATCH ?"+where, expression).Scan(&raw); err != nil {
		return nil, fmt.Errorf("searchfile: match %s: %w", expression, err)
	}
	_ = conn.Raw(func(c any) error {
		if status, ok := c.(sqlite.DBStatus); ok {
			if pages, _, err := status.Status(sqlite.DBStatusCacheMiss, true); err == nil {
				ix.pages.Add(int64(pages))
			}
		}
		return nil
	})
	keys := make([]int64, len(raw)/8)
	for i := range keys {
		keys[i] = int64(binary.LittleEndian.Uint64(raw[8*i:]))
	}
	if !slices.IsSorted(keys) {
		slices.Sort(keys)
	}
	return slices.Compact(keys), nil
}

// Pages is how many pages (8 KB) of the file searches have read since it was
// opened, from the system's memory or from the disk.
func (ix *Index) Pages() int64 { return ix.pages.Load() }

// Snapshot returns what is in memory now.
func (ix *Index) Snapshot() *Snapshot { return ix.snap.Load() }

// Match returns the ordinals in s of the titles with a name for the expression,
// in order; with own only the titles' own names count.
func (ix *Index) Match(ctx context.Context, s *Snapshot, expression string, own bool) ([]uint32, error) {
	where := ""
	if own {
		where = fmt.Sprintf(" AND rowid&%d<%d", slots-1, ownSlots)
	}
	question := expression + where
	if set, ok := ix.sets.get(s.names, question); ok {
		return set, nil
	}
	keys, err := ix.matchKeys(ctx, expression, where)
	if err != nil {
		return nil, err
	}
	set := make([]uint32, 0, len(keys))
	at := 0
	for _, key := range keys {
		// Both lists are in key order: look a little further each time, and
		// ever further where they are sparse.
		step := 1
		for at+step < len(s.keys) && s.keys[at+step] < key {
			at += step
			step *= 2
		}
		found, ok := slices.BinarySearch(s.keys[at:min(len(s.keys), at+step+1)], key)
		at += found
		if ok {
			set = append(set, uint32(at))
		}
	}
	ix.sets.put(s.names, question, set)
	return set, nil
}

// OtherNames returns the names of titles that are not their own (Title.Other), of those
// that the file has.
func (ix *Index) OtherNames(ctx context.Context, keys []int64) (map[int64][]string, error) {
	out := make(map[int64][]string, len(keys))
	for chunk := range slices.Chunk(keys, 500) {
		args := make([]any, len(chunk))
		for i, key := range chunk {
			args[i] = key
		}
		rows, err := ix.db.QueryContext(ctx, `SELECT key,own,names FROM titles WHERE key IN (?`+strings.Repeat(",?", len(chunk)-1)+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var key int64
			var own int
			var names string
			if err := rows.Scan(&key, &own, &names); err != nil {
				rows.Close()
				return nil, err
			}
			if all := strings.Split(names, "\n"); own <= len(all) {
				out[key] = all[own:]
			}
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// MatchSeries returns the ordinals of the films whose collection's name matches.
func (ix *Index) MatchSeries(ctx context.Context, s *Snapshot, expression string) ([]uint32, error) {
	ids, err := ix.matchKeys(ctx, expression, "")
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	for i := range ids {
		ids[i] = -ids[i]
	}
	slices.Sort(ids)
	var set []uint32
	for ord, id := range s.series {
		if id != 0 && s.Kind(uint32(ord)) == Movie {
			if _, ok := slices.BinarySearch(ids, id); ok {
				set = append(set, uint32(ord))
			}
		}
	}
	return set, nil
}

// sets keeps the answers of the last searches: a viewer types on, pages, and
// an app asks for each kind by itself.
type sets struct {
	mu    sync.Mutex
	names uint64
	held  map[string][]uint32
	order []string
	size  int
}

// setsHeld is how many titles the kept answers may have together: 16 MB.
const setsHeld = 4 << 20

func (c *sets) get(names uint64, question string) ([]uint32, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.names != names {
		return nil, false
	}
	set, ok := c.held[question]
	return set, ok
}

func (c *sets) put(names uint64, question string, set []uint32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if names < c.names || len(set) > setsHeld/2 {
		return
	}
	if c.names != names || c.held == nil {
		c.names, c.held, c.order, c.size = names, map[string][]uint32{}, nil, 0
	}
	if _, ok := c.held[question]; ok {
		return
	}
	for len(c.order) > 0 && (c.size+len(set) > setsHeld || len(c.order) >= 256) {
		c.size -= len(c.held[c.order[0]])
		delete(c.held, c.order[0])
		c.order = c.order[1:]
	}
	c.held[question], c.order, c.size = set, append(c.order, question), c.size+len(set)
}
