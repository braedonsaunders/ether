package catalog

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// postingsAlone asks renderRankedPostingRanks for the postings of an arm as
// they are ranked, without the titles and without a policy.
const postingsAlone = "postings alone"

// A window reads this many ranked postings for each that the page needs, and
// more where the policy admitted too few.
const (
	postingWindowSlack = 2
	postingWindowMin   = 48
	postingWindowGrow  = 8
)

// admittedPostings is renderStoredPostingRanks for the first page on SQLite:
// each arm's first prefix titles that the policy admits, with a title's best
// rank and score. ok is false when it can't tell, and the caller asks SQL.
//
// The policy of a viewer with several libraries is tens of kilobytes. Written
// into every read of every arm it made a statement of 200 to 450 KB for each
// new word, and preparing that took longer than the search. Here an arm is a
// small statement whose text doesn't depend on the word, so a connection keeps
// it prepared, and the policy stands in one statement about the titles found.
//
// An arm's postings come in rank order. The first prefix of them that the
// policy admits are what the arm would have returned with the policy in it, as
// long as that many were found or the arm has no more.
func (c *Catalog) admittedPostings(ctx context.Context, arms []storedPostingArm, policy string, policyArgs []any, prefix int) (hits []core.TitleSearchKey, ok bool, err error) {
	if prefix <= 0 || policy == "" || store.DialectOf(c.db) != store.SQLite || !c.storedRankReady(ctx) {
		return nil, false, nil
	}
	db := c.metadataReader(ctx)
	policySQL := store.PlanOnce(db, "SELECT t.key FROM json_each(?) r CROSS JOIN catalog_titles t WHERE t.key=r.value AND ("+policy+")")
	admitted := map[core.RatingKey]bool{}
	best := map[core.RatingKey]core.TitleSearchKey{}
	width := max(prefix*postingWindowSlack, postingWindowMin)
	for round := 0; len(arms) > 0; round++ {
		if round == 2 {
			// The policy admits few titles. Only a read with the policy in it
			// can walk on to the next one.
			return nil, false, nil
		}
		lists := make([][]core.TitleSearchKey, len(arms))
		var unknown []core.RatingKey
		for i, arm := range arms {
			if lists[i], err = c.readPostings(ctx, arm, width); err != nil {
				return nil, false, err
			}
			for _, hit := range lists[i] {
				if _, known := admitted[hit.Key]; !known {
					admitted[hit.Key] = false
					unknown = append(unknown, hit.Key)
				}
			}
		}
		if err := readKeys(ctx, db, policySQL, unknown, policyArgs, admitted); err != nil {
			return nil, false, err
		}
		var short []storedPostingArm
		for i, list := range lists {
			taken := make([]core.TitleSearchKey, 0, prefix)
			for _, hit := range list {
				if len(taken) < prefix && admitted[hit.Key] {
					taken = append(taken, hit)
				}
			}
			if len(taken) < prefix && len(list) == width {
				short = append(short, arms[i])
				continue
			}
			for _, hit := range taken {
				if had, ok := best[hit.Key]; ok {
					hit.NameRank, hit.Score = max(hit.NameRank, had.NameRank), max(hit.Score, had.Score)
				}
				best[hit.Key] = hit
			}
		}
		arms = short
		width *= postingWindowGrow
	}
	hits = make([]core.TitleSearchKey, 0, len(best))
	for _, hit := range best {
		hits = append(hits, hit)
	}
	slices.SortFunc(hits, func(a, b core.TitleSearchKey) int { return cmp.Compare(a.Key, b.Key) })
	return hits, true, nil
}

// readKeys marks the keys that query, about the JSON list in its first
// argument, returns.
func readKeys(ctx context.Context, db *sql.DB, query string, keys []core.RatingKey, args []any, found map[core.RatingKey]bool) error {
	if len(keys) == 0 {
		return nil
	}
	raw, err := json.Marshal(keys)
	if err != nil {
		return err
	}
	rows, err := store.QueryRead(ctx, db, query, append([]any{string(raw)}, args...)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			return err
		}
		found[key] = true
	}
	return rows.Err()
}

// readPostings reads the first width postings of one arm in rank order.
func (c *Catalog) readPostings(ctx context.Context, arm storedPostingArm, width int) ([]core.TitleSearchKey, error) {
	source := c.renderRankedPostingRanks([]storedPostingArm{arm}, postingsAlone, nil, width, false, false)
	if source.sql == "" {
		return nil, nil
	}
	db := c.metadataReader(ctx)
	rows, err := store.QueryRead(ctx, db, store.PlanOnce(db, "SELECT key,name_rank,score FROM ("+source.sql+")"), source.args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var hits []core.TitleSearchKey
	for rows.Next() {
		var hit core.TitleSearchKey
		if err := rows.Scan(&hit.Key, &hit.NameRank, &hit.Score); err != nil {
			return nil, err
		}
		hits = append(hits, hit)
	}
	slices.SortFunc(hits, func(a, b core.TitleSearchKey) int {
		return cmp.Or(cmp.Compare(b.Score, a.Score), cmp.Compare(a.Key, b.Key))
	})
	return hits, rows.Err()
}
