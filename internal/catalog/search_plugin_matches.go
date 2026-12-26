package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/viewerpolicy"
)

// readRankedPage reads a page of size matches with read, first without the
// plugins' items where beside is set: beside films and shows such an item leads
// no group and scores at most the discount. Where the catalogue fills the page
// above that, the plugins' matches need not be ranked, however many a word like
// "the" has.
func (c *Catalog) readRankedPage(size int, beside bool, plugins *[]core.StoredPluginSearchRank, read func() ([]rootSearchRank, error)) ([]rootSearchRank, error) {
	if ranks := *plugins; beside && len(ranks) > 0 {
		*plugins = nil
		ranked, err := read()
		*plugins = ranks
		if err != nil || len(ranked) == size && size > 0 && (sameNameGroup(ranked[size-1].nameRank) || ranked[size-1].score > core.PluginSearchDiscount) {
			return ranked, err
		}
	}
	return read()
}

// pluginMatches is how many plugin items a search finds beside films and shows,
// whether one of them is named like the query, and which live titles are among
// them.
type pluginMatches struct {
	total int
	named bool
	live  map[core.RatingKey]core.TitleNameRank
}

// keptPluginMatches holds the last of them. They hold until a plugin library or
// what viewers' rules read is written, for a minute at most.
type keptPluginMatches struct {
	mu sync.Mutex
	m  map[[sha256.Size]byte]keptPluginCount
}

type keptPluginCount struct {
	items, schema, rules, minute int64
	matches                      pluginMatches
}

const maxKeptPluginMatches = 256

// countPluginMatches counts the matches of all plugin libraries, an item that
// two of them admit once.
func (c *Catalog) countPluginMatches(ctx context.Context, sources []core.StoredPluginSearchRank, live []rootSearchRank) (out pluginMatches, err error) {
	db := c.metadataReader(ctx)
	var parts []string
	var args []any
	for _, source := range sources {
		sql, bind := source.SQL, source.Args
		if source.CountSQL != "" {
			sql, bind = source.CountSQL, source.CountArgs
		}
		parts = append(parts, "SELECT key,name_rank,score FROM ("+sql+")")
		args = append(args, bind...)
	}
	matches := parts[0]
	if len(parts) > 1 {
		matches = "SELECT key,MAX(name_rank) AS name_rank,MAX(score) AS score FROM (" + strings.Join(parts, " UNION ALL ") + ") GROUP BY key"
	}
	query := "SELECT COUNT(*),COALESCE(MAX(p.name_rank),0)>0 OR COALESCE(MAX(p.score),0)>=0.83"
	if len(live) > 0 {
		keys := make([]core.RatingKey, len(live))
		for i, row := range live {
			keys[i] = row.key
		}
		in, bound := c.keyMembership("p.key", false, keys)
		query += ",COALESCE(json_group_array(json_array(p.key,p.name_rank)) FILTER (WHERE " + in + "),'[]')"
		args = append(append([]any(nil), bound...), args...)
	} else {
		query += ",'[]'"
	}
	query += " FROM (" + matches + ") p"

	want := keptPluginCount{minute: c.minuteBucket()}
	stamp := func() (items, schema, rules int64, ok bool) {
		err := db.QueryRowContext(ctx, "SELECT d.revision,s.revision FROM plugin_catalogue_revision d CROSS JOIN plugin_catalogue_schema_revision s WHERE d.id=1 AND s.id=1").Scan(&items, &schema)
		if err != nil {
			return 0, 0, 0, false
		}
		rules, err = viewerpolicy.Read(ctx, db)
		return items, schema, rules, err == nil && rules > 0
	}
	// What the viewer has watched is in no stamp.
	keeps := !strings.Contains(query, "state_")
	if keeps {
		want.items, want.schema, want.rules, keeps = stamp()
	}
	slot := sha256.Sum256([]byte(query + "\x00" + fmt.Sprintf("%#v", args)))
	if keeps {
		c.pluginMatches.mu.Lock()
		kept, ok := c.pluginMatches.m[slot]
		c.pluginMatches.mu.Unlock()
		if ok && kept.items == want.items && kept.schema == want.schema && kept.rules == want.rules && kept.minute == want.minute {
			return kept.matches, nil
		}
	}
	var found string
	if err := db.QueryRowContext(ctx, store.PlanOnce(db, query), args...).Scan(&out.total, &out.named, &found); err != nil {
		return out, err
	}
	var rows [][2]int64
	if err := json.Unmarshal([]byte(found), &rows); err != nil {
		return out, err
	}
	out.live = make(map[core.RatingKey]core.TitleNameRank, len(rows))
	for _, row := range rows {
		// Beside films and shows a plugin's item is never an exact name.
		out.live[core.RatingKey(row[0])] = min(core.TitleNameRank(row[1]), core.NearTitleName)
	}
	if keeps {
		if items, schema, rules, ok := stamp(); ok && items == want.items && schema == want.schema && rules == want.rules {
			want.matches = out
			c.pluginMatches.mu.Lock()
			if c.pluginMatches.m == nil || len(c.pluginMatches.m) >= maxKeptPluginMatches {
				c.pluginMatches.m = map[[sha256.Size]byte]keptPluginCount{}
			}
			c.pluginMatches.m[slot] = want
			c.pluginMatches.mu.Unlock()
		}
	}
	return out, nil
}
