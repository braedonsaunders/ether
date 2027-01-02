package catalog

import (
	"context"
	"fmt"
	"maps"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

// A rule condition that only the database can answer is asked of all the titles
// that a request is about to judge, in one read, instead of once per title.

type ruleMatchesKey struct{}

// ruleMatches is what one request has announced and read. A catalogue write
// drops the answers, and the next check reads again.
type ruleMatches struct {
	catalog *Catalog

	mu         sync.Mutex
	generation uint64
	titles     []core.RatingKey // as announced, each once
	announced  map[core.RatingKey]struct{}
	conditions map[string]*ruleAnswers // by predicate
}

type ruleAnswers struct {
	asked   int // how far into titles this condition has read
	matches map[core.RatingKey]bool
}

// ruleMatches returns the request's, or else the one that ctx carries. A request
// memo ends with the response or when that becomes a stream.
func (c *Catalog) ruleMatches(ctx context.Context) *ruleMatches {
	if reqmemo.Active(ctx) {
		m, _ := reqmemo.Do(ctx, fmt.Sprintf("catalog:rule-matches:%p", c), func() (*ruleMatches, error) {
			return &ruleMatches{catalog: c}, nil
		})
		return m
	}
	if m, ok := ctx.Value(ruleMatchesKey{}).(*ruleMatches); ok && m.catalog == c {
		return m
	}
	return nil
}

// JudgeTogether announces titles whose rules the checks on the returned context
// are about to ask. It reads nothing.
func (c *Catalog) JudgeTogether(ctx context.Context, keys []core.RatingKey) context.Context {
	if len(keys) == 0 {
		return ctx
	}
	m := c.ruleMatches(ctx)
	if m == nil {
		m = &ruleMatches{catalog: c}
		ctx = context.WithValue(ctx, ruleMatchesKey{}, m)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.announced == nil {
		m.announced = make(map[core.RatingKey]struct{}, len(keys))
	}
	for _, key := range keys {
		if _, ok := m.announced[key]; !ok && key != 0 {
			m.announced[key] = struct{}{}
			m.titles = append(m.titles, key)
		}
	}
	return ctx
}

// judgeTogether is JudgeTogether for titles. Rules judge films and shows, and a
// season or episode goes by its show.
func (c *Catalog) judgeTogether(ctx context.Context, titles []core.Title) context.Context {
	keys := make([]core.RatingKey, 0, len(titles))
	for i := range titles {
		keys = append(keys, titles[i].Key, titles[i].ShowKey)
	}
	return c.JudgeTogether(ctx, keys)
}

// ruleMatcher checks one compiled rule condition for a title.
func (c *Catalog) ruleMatcher(predicate string, args []any) func(context.Context, *core.Title) bool {
	id := fmt.Sprintf("%s\x00%#v", predicate, args)
	return func(ctx context.Context, t *core.Title) bool {
		if t == nil || t.Key == 0 {
			return false
		}
		m := c.ruleMatches(ctx)
		if m == nil {
			// A title looked up by itself: one indexed point read.
			var count int
			err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_titles t WHERE t.key=? AND (`+predicate+`)`, append([]any{int64(t.Key)}, args...)...).Scan(&count)
			return err == nil && count > 0
		}
		generation := c.writeGen.Load()
		m.mu.Lock()
		if m.generation != generation {
			m.generation, m.conditions = generation, nil
		}
		if m.conditions == nil {
			m.conditions = map[string]*ruleAnswers{}
		}
		answers := m.conditions[id]
		if answers == nil {
			answers = &ruleAnswers{matches: map[core.RatingKey]bool{}}
			m.conditions[id] = answers
		}
		if match, ok := answers.matches[t.Key]; ok {
			m.mu.Unlock()
			return match
		}
		// This title, with those announced since the condition last read.
		ask := []core.RatingKey{t.Key}
		for _, key := range m.titles[answers.asked:] {
			if _, ok := answers.matches[key]; !ok && key != t.Key {
				ask = append(ask, key)
			}
		}
		answers.asked = len(m.titles)
		m.mu.Unlock()
		// Not under the lock: a caller can hold a database connection.
		read, err := c.readRuleMatches(ctx, predicate, args, ask)
		if err != nil && len(ask) > 1 {
			// The title by itself, as if nothing had been announced.
			read, err = c.readRuleMatches(ctx, predicate, args, ask[:1])
		}
		if err != nil {
			return false
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		maps.Copy(answers.matches, read)
		return read[t.Key]
	}
}

// readRuleMatches says of each of keys whether it matches predicate, which
// reads catalog_titles AS t. A title the catalogue does not hold does not.
func (c *Catalog) readRuleMatches(ctx context.Context, predicate string, args []any, keys []core.RatingKey) (map[core.RatingKey]bool, error) {
	read := make(map[core.RatingKey]bool, len(keys))
	for _, key := range keys {
		read[key] = false
	}
	rows, err := store.QueryRead(ctx, c.db, keyedTitleRows(c.db, "t.key", "", predicate), append([]any{ratingKeyJSON(keys)}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		read[key] = true
	}
	return read, rows.Err()
}
