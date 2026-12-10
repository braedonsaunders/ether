package catalog

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("catalog", 38, `CREATE TABLE catalog_owner_tags (key BIGINT NOT NULL, tag TEXT NOT NULL, PRIMARY KEY(key,tag)); CREATE INDEX catalog_owner_tags_value ON catalog_owner_tags(tag,key);`)
}

// maxTitleTags is the most owner tags one title carries.
const maxTitleTags = 16

// maxBulkTagTitles bounds one bulk tag request.
const maxBulkTagTitles = 5000

// ownerTagRefresh is how stale the in-memory tag index may grow before a
// lookup reloads it in the background. Tags written on this node update the
// index at once; the reload picks up writes made by other cluster nodes, a
// restore, or a title rematch.
const ownerTagRefresh = 30 * time.Second

// NormalizeTag folds an owner tag the way it is stored: trimmed and
// lower-cased. It reports false for an empty or over-long tag.
func NormalizeTag(tag string) (string, bool) {
	tag = strings.ToLower(strings.TrimSpace(tag))
	if tag == "" || utf8.RuneCountInString(tag) > 64 {
		return "", false
	}
	return tag, true
}

func normalizeTags(tags []string) ([]string, error) {
	seen := map[string]bool{}
	out := make([]string, 0, len(tags))
	for _, tag := range tags {
		clean, ok := NormalizeTag(tag)
		if !ok {
			return nil, errors.New("invalid tag")
		}
		if !seen[clean] {
			seen[clean] = true
			out = append(out, clean)
		}
	}
	sort.Strings(out)
	return out, nil
}

// ownerTagMatch is an SQL predicate true when any of keys (title key
// expressions) carries one of tags.
func ownerTagMatch(tags []string, keys ...string) (string, []any) {
	folded := make([]string, 0, len(tags))
	for _, tag := range tags {
		if clean, ok := NormalizeTag(tag); ok {
			folded = append(folded, clean)
		}
	}
	if len(folded) == 0 || len(keys) == 0 {
		return "1=0", nil
	}
	var parts []string
	var args []any
	for _, key := range keys {
		parts = append(parts, "EXISTS (SELECT 1 FROM catalog_owner_tags ot WHERE ot.key="+key+" AND ot.tag IN ("+placeholders(len(folded))+"))")
		for _, tag := range folded {
			args = append(args, tag)
		}
	}
	return "(" + strings.Join(parts, " OR ") + ")", args
}

// ownerTagConds compiles f's owner-tag predicates (RequireAnyTags,
// ExcludeTags, AnyOwnerTag) over keys: a title's own key and, for an
// episode or season, its show's.
func ownerTagConds(f *core.Filter, keys ...string) ([]string, []any) {
	if f == nil {
		return nil, nil
	}
	var conds []string
	var args []any
	if len(f.RequireAnyTags) > 0 {
		q, a := ownerTagMatch(f.RequireAnyTags, keys...)
		conds = append(conds, q)
		args = append(args, a...)
	}
	if len(f.ExcludeTags) > 0 {
		q, a := ownerTagMatch(f.ExcludeTags, keys...)
		conds = append(conds, "NOT "+q)
		args = append(args, a...)
	}
	if f.AnyOwnerTag {
		var parts []string
		for _, key := range keys {
			parts = append(parts, "EXISTS (SELECT 1 FROM catalog_owner_tags ot WHERE ot.key="+key+")")
		}
		if len(parts) == 0 {
			parts = []string{"1=0"}
		}
		conds = append(conds, "("+strings.Join(parts, " OR ")+")")
	}
	return conds, args
}

// ownerTagIndex is every owner tag in memory, so policy checks on single
// titles (playback, detail pages, Home rows) need no query.
type ownerTagIndex struct {
	mu        sync.Mutex
	loaded    bool
	byKey     map[core.RatingKey][]string
	counts    map[string]int
	loadedAt  time.Time
	version   uint64 // advances on each local write
	reloading bool
}

func (c *Catalog) reloadOwnerTags(ctx context.Context) error {
	idx := &c.ownerTags
	idx.mu.Lock()
	version := idx.version
	idx.mu.Unlock()
	rows, err := c.db.QueryContext(ctx, `SELECT key, tag FROM catalog_owner_tags ORDER BY key, tag`)
	if err != nil {
		return err
	}
	byKey := map[core.RatingKey][]string{}
	counts := map[string]int{}
	for rows.Next() {
		var key int64
		var tag string
		if err := rows.Scan(&key, &tag); err != nil {
			rows.Close()
			return err
		}
		byKey[core.RatingKey(key)] = append(byKey[core.RatingKey(key)], tag)
		counts[tag]++
	}
	err = rows.Close()
	if err == nil {
		err = rows.Err()
	}
	if err != nil {
		return err
	}
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if idx.version != version {
		// A local write landed during the read; keep its result and let
		// the next lookup reload.
		idx.loadedAt = time.Time{}
		return nil
	}
	idx.byKey, idx.counts, idx.loaded, idx.loadedAt = byKey, counts, true, time.Now()
	return nil
}

// ownerTagsCurrent returns the index under its lock, starting a background
// reload when it is stale. The caller must unlock idx.mu.
func (c *Catalog) ownerTagsCurrent() *ownerTagIndex {
	idx := &c.ownerTags
	idx.mu.Lock()
	if !idx.reloading && (!idx.loaded || time.Since(idx.loadedAt) > ownerTagRefresh) {
		idx.reloading = true
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_ = c.reloadOwnerTags(ctx) // on error keep the last index; the next lookup retries
			idx.mu.Lock()
			idx.reloading = false
			idx.mu.Unlock()
		}()
	}
	return idx
}

// OwnerTagsOf returns the owner tags of key and, when showKey is set, of
// its show. ok is false while the index has never loaded: a policy that
// reads tags must then refuse.
func (c *Catalog) OwnerTagsOf(key, showKey core.RatingKey) (tags []string, ok bool) {
	if c == nil {
		return nil, false
	}
	idx := c.ownerTagsCurrent()
	defer idx.mu.Unlock()
	if !idx.loaded {
		return nil, false
	}
	tags = append(tags, idx.byKey[key]...)
	if showKey != 0 && showKey != key {
		tags = append(tags, idx.byKey[showKey]...)
	}
	return tags, true
}

// OwnerTagInUse reports whether some title carries tag.
func (c *Catalog) OwnerTagInUse(tag string) bool {
	clean, ok := NormalizeTag(tag)
	if c == nil || !ok {
		return false
	}
	idx := c.ownerTagsCurrent()
	defer idx.mu.Unlock()
	return idx.counts[clean] > 0
}

// OwnerTagCount is one owner tag and how many titles carry it.
type OwnerTagCount struct {
	Tag   string `json:"tag"`
	Count int    `json:"count"`
}

// OwnerTagCounts lists every owner tag in use, most used first.
func (c *Catalog) OwnerTagCounts(ctx context.Context) ([]OwnerTagCount, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT tag, COUNT(*) FROM catalog_owner_tags GROUP BY tag ORDER BY COUNT(*) DESC, tag ASC LIMIT 500`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []OwnerTagCount{}
	for rows.Next() {
		var row OwnerTagCount
		if err := rows.Scan(&row.Tag, &row.Count); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// setIndexedTags records a committed local write in the index.
func (c *Catalog) setIndexedTags(changes map[core.RatingKey][]string) {
	idx := &c.ownerTags
	idx.mu.Lock()
	defer idx.mu.Unlock()
	idx.version++
	if !idx.loaded {
		return
	}
	for key, tags := range changes {
		for _, old := range idx.byKey[key] {
			if idx.counts[old]--; idx.counts[old] <= 0 {
				delete(idx.counts, old)
			}
		}
		if len(tags) == 0 {
			delete(idx.byKey, key)
			continue
		}
		idx.byKey[key] = append([]string(nil), tags...)
		for _, tag := range tags {
			idx.counts[tag]++
		}
	}
}

// staleOwnerTags makes the next lookup reload the index from the database,
// after a write that changed tags in SQL (a new manual title, a rematch).
func (c *Catalog) staleOwnerTags() {
	idx := &c.ownerTags
	idx.mu.Lock()
	idx.version++
	idx.loadedAt = time.Time{}
	idx.mu.Unlock()
}

func (c *Catalog) TitleTags(ctx context.Context, key core.RatingKey) ([]string, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT tag FROM catalog_owner_tags WHERE key=? ORDER BY tag`, int64(key))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	tags := []string{}
	for rows.Next() {
		var tag string
		if err := rows.Scan(&tag); err != nil {
			return nil, err
		}
		tags = append(tags, tag)
	}
	return tags, rows.Err()
}

func readTitleTags(ctx context.Context, tx *sql.Tx, key core.RatingKey) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT tag FROM catalog_owner_tags WHERE key=? ORDER BY tag`, int64(key))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var tags []string
	for rows.Next() {
		var tag string
		if err := rows.Scan(&tag); err != nil {
			return nil, err
		}
		tags = append(tags, tag)
	}
	return tags, rows.Err()
}

func writeTitleTags(ctx context.Context, tx *sql.Tx, key core.RatingKey, tags []string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM catalog_owner_tags WHERE key=?`, int64(key)); err != nil {
		return err
	}
	for _, tag := range tags {
		if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_owner_tags(key,tag) VALUES(?,?)`, int64(key), tag); err != nil {
			return err
		}
	}
	return nil
}

// SetTitleTags writes bounded owner annotations without changing provider facts.
func (c *Catalog) SetTitleTags(ctx context.Context, key core.RatingKey, tags []string) error {
	if len(tags) > maxTitleTags {
		return errors.New("use at most 16 tags")
	}
	clean, err := normalizeTags(tags)
	if err != nil {
		return err
	}
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var present int
	if err = tx.QueryRowContext(ctx, `SELECT 1 FROM catalog_titles WHERE key=?`, int64(key)).Scan(&present); errors.Is(err, sql.ErrNoRows) {
		return core.ErrNotFound
	} else if err != nil {
		return err
	}
	old, err := readTitleTags(ctx, tx, key)
	if err != nil {
		return err
	}
	if strings.Join(old, "\x00") == strings.Join(clean, "\x00") {
		return nil
	}
	if err = writeTitleTags(ctx, tx, key, clean); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	c.setIndexedTags(map[core.RatingKey][]string{key: clean})
	c.writeGen.Add(1)
	return nil
}

// BulkTagResult reports a bulk tag edit.
type BulkTagResult struct {
	Changed int `json:"changed"`
	// Skipped lists titles that would carry more than 16 tags or that are
	// not in the catalogue.
	Skipped []core.RatingKey `json:"skipped,omitempty"`
}

// BulkTags adds and removes owner tags on many titles in one transaction.
// A title that would end up with more than 16 tags keeps its tags and is
// reported in Skipped.
func (c *Catalog) BulkTags(ctx context.Context, keys []core.RatingKey, add, remove []string) (BulkTagResult, error) {
	var out BulkTagResult
	if len(keys) == 0 {
		return out, nil
	}
	if len(keys) > maxBulkTagTitles {
		return out, errors.New("choose at most 5000 titles")
	}
	if len(add) == 0 && len(remove) == 0 {
		return out, errors.New("choose a tag to add or remove")
	}
	if len(add) > maxTitleTags || len(remove) > maxTitleTags {
		return out, errors.New("use at most 16 tags")
	}
	adds, err := normalizeTags(add)
	if err != nil {
		return out, err
	}
	removes, err := normalizeTags(remove)
	if err != nil {
		return out, err
	}
	drop := map[string]bool{}
	for _, tag := range removes {
		drop[tag] = true
	}
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	changes := map[core.RatingKey][]string{}
	seen := map[core.RatingKey]bool{}
	for _, key := range keys {
		if seen[key] {
			continue
		}
		seen[key] = true
		var present int
		if err := tx.QueryRowContext(ctx, `SELECT 1 FROM catalog_titles WHERE key=?`, int64(key)).Scan(&present); errors.Is(err, sql.ErrNoRows) {
			out.Skipped = append(out.Skipped, key)
			continue
		} else if err != nil {
			return BulkTagResult{}, err
		}
		old, err := readTitleTags(ctx, tx, key)
		if err != nil {
			return BulkTagResult{}, err
		}
		var next []string
		for _, tag := range old {
			if !drop[tag] {
				next = append(next, tag)
			}
		}
		next = append(next, adds...)
		next, _ = normalizeTags(next)
		if len(next) > maxTitleTags {
			out.Skipped = append(out.Skipped, key)
			continue
		}
		if strings.Join(old, "\x00") == strings.Join(next, "\x00") {
			continue
		}
		if err := writeTitleTags(ctx, tx, key, next); err != nil {
			return BulkTagResult{}, err
		}
		changes[key] = next
	}
	if len(changes) == 0 {
		return out, nil
	}
	if err := tx.Commit(); err != nil {
		return BulkTagResult{}, err
	}
	out.Changed = len(changes)
	c.setIndexedTags(changes)
	c.writeGen.Add(1)
	return out, nil
}
