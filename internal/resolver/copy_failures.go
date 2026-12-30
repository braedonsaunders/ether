package resolver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const legacyNZBAnswersBackfill = "resolver_legacy_nzb_answers_backfill"

const legacyNZBAnswer = `answer_policy=0 AND (reason LIKE '%not an NZB%' OR reason LIKE '%nzb: invalid document%')`

func init() {
	// copy is the NZB content a note speaks of. One copy has several names (each
	// indexer's release, the upload by its facts), and those can change after the note.
	store.Register("resolver", 30, `
ALTER TABLE resolver_failed_grabs ADD COLUMN copy TEXT NOT NULL DEFAULT '';
CREATE INDEX resolver_failed_grabs_copy ON resolver_failed_grabs(copy);
CREATE TABLE resolver_copy_holders (
  id INTEGER PRIMARY KEY,
  holders TEXT NOT NULL
);`)
	// An earlier build deleted these rows in 31. Keep that version valid
	// for databases that already recorded it and defer the cleanup in 32.
	store.Register("resolver", 31, "")
	store.Register("resolver", 32, `
ALTER TABLE resolver_failed_grabs ADD COLUMN answer_policy INTEGER NOT NULL DEFAULT 0;
`+store.BackfillPending(legacyNZBAnswersBackfill))
	store.RegisterRangeBackfill(legacyNZBAnswersBackfill, "resolver", 32, "resolver_failed_grabs", "content_id", 500,
		[]string{`DELETE FROM resolver_failed_grabs WHERE $range AND ` + legacyNZBAnswer}, nil)
}

// copyOf is the NZB content among the keys of a release, "" before it was fetched.
func copyOf(keys []string) string {
	for _, k := range keys {
		if content := unscopedNZBContentID(k); content != "" {
			return content
		}
	}
	return ""
}

// aboutReading reports an automatic block for a copy that could not be read. Another
// account, or the same one later, may hold it whole. A file that is the wrong one stays so.
func (m badMark) aboutReading() bool {
	return !m.manual && !slices.ContainsFunc([]string{core.ReasonOtherTitle, core.ErrWrongContent.Error(), core.ErrNotMediaFile.Error(), core.ReasonNotMediaFile},
		func(other string) bool { return strings.Contains(m.reason, other) })
}

// forgetCopyFailures is the one place that knows where the failure of a copy is noted.
// It forgets what is noted of the copy with this content and under its keys, or of every
// copy when content is "". A new memory of failures belongs here too. What an owner
// blocked stays, and so does what a file is.
func (s *Service) forgetCopyFailures(ctx context.Context, content string, keys []string) error {
	gone := s.forgetCopyFailuresHere(content, keys)
	if s.db == nil {
		return nil
	}
	if content == "" {
		if err := s.clearSourceRows(ctx, "resolver_failed_grabs"); err != nil {
			return err
		}
	} else {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM resolver_failed_grabs WHERE copy=?`, content); err != nil {
			return err
		}
		for chunk := range slices.Chunk(keys, 200) {
			if _, err := s.db.ExecContext(ctx, `DELETE FROM resolver_failed_grabs WHERE content_id IN (`+store.Placeholders(len(chunk))+`)`, anys(chunk)...); err != nil {
				return err
			}
		}
	}
	blocks, err := s.readingBlocks(ctx, content, append(gone, keys...))
	if err != nil {
		return err
	}
	for chunk := range slices.Chunk(blocks, 200) {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM resolver_bad WHERE manual=0 AND release_id IN (`+store.Placeholders(len(chunk))+`)`, anys(chunk)...); err != nil {
			return err
		}
	}
	s.con.mu.Lock()
	for _, id := range blocks {
		if !s.con.blocks[id].Manual {
			delete(s.con.blocks, id)
		}
		delete(s.con.checks, id)
	}
	if content == "" { // another node may have deleted the rows first
		maps.DeleteFunc(s.con.blocks, func(_ string, b BlockEntry) bool { return !b.Manual && (badMark{reason: b.Reason}).aboutReading() })
	}
	s.con.mu.Unlock()
	if content == "" {
		return nil // every node forgets all by itself when the accounts change
	}
	for _, id := range blocks {
		s.notify("bad:" + id)
	}
	s.notify("copyread:" + content)
	return nil
}

// forgetCopyFailuresHere is the part of forgetCopyFailures in this process. It returns
// the names under which the copy was noted, and none when every copy is meant: there can
// be many thousands, and a Play waits for the lock.
func (s *Service) forgetCopyFailuresHere(content string, keys []string) (gone []string) {
	about := func(key, copy string) bool {
		if content == "" {
			return true
		}
		if copy != content && !slices.Contains(keys, key) {
			return false
		}
		gone = appendUniqueKey(gone, key)
		return true
	}
	s.mu.Lock()
	maps.DeleteFunc(s.failedHealth, func(k string, m failedHealthMark) bool { return about(k, m.copy) })
	maps.DeleteFunc(s.failedGrabs, func(k string, m failedGrabMark) bool { return about(k, m.copy) })
	maps.DeleteFunc(s.bad, func(k string, m badMark) bool { return m.aboutReading() && about(k, m.copy) })
	maps.DeleteFunc(s.badContent, func(k string, m badMark) bool { return m.aboutReading() && about(k, m.copy) })
	if content == "" {
		clear(s.failedUncached)
	}
	s.mu.Unlock()
	if content == "" {
		s.usenetVerdicts.Clear()
	} else {
		s.usenetVerdicts.Delete(content)
		for _, id := range append(slices.Clone(keys), gone...) {
			urlKey, hash, _ := s.usenetKeysForReleaseID(id, nil)
			s.usenetVerdicts.Delete(urlKey, hash)
		}
	}
	s.InvalidateDetailVariants()
	return gone
}

// readingBlocks lists the stored automatic blocks of a copy that could not be read.
func (s *Service) readingBlocks(ctx context.Context, content string, keys []string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT release_id,content_id,reason FROM resolver_bad WHERE manual=0`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id, cid, reason string
		if err := rows.Scan(&id, &cid, &reason); err != nil {
			return nil, err
		}
		if (badMark{reason: reason}).aboutReading() &&
			(content == "" || unscopedNZBContentID(cid) == content || slices.Contains(keys, id) || cid != "" && slices.Contains(keys, cid)) {
			out = append(out, id)
		}
	}
	return out, rows.Err()
}

func anys(in []string) []any {
	out := make([]any, len(in))
	for i, v := range in {
		out[i] = v
	}
	return out
}

// noteCopyHolders writes down which accounts and addresses the noted failures speak for.
// At a start, others than those stored mean that the accounts changed while the server
// was off: what is noted is forgotten then, as it is for a change while it runs.
func (s *Service) noteCopyHolders(ctx context.Context, holders map[string]string, start bool) {
	if s.db == nil {
		return
	}
	// The addresses may carry keys: only their fingerprints are stored.
	now := make(map[string]string, len(holders))
	for id, v := range holders {
		sum := sha256.Sum256([]byte(v))
		now[id] = hex.EncodeToString(sum[:8])
	}
	var raw string
	var old map[string]string
	if err := s.db.QueryRowContext(ctx, `SELECT holders FROM resolver_copy_holders WHERE id=1`).Scan(&raw); err == nil {
		_ = json.Unmarshal([]byte(raw), &old)
	}
	if maps.Equal(old, now) {
		return
	}
	if start && copyHoldersChanged(old, now) {
		if err := s.forgetCopyFailures(ctx, "", nil); err != nil {
			s.log.Warn("forget failed copies", "err", err)
			return
		}
	}
	encoded, err := json.Marshal(now)
	if err == nil {
		_, err = s.db.ExecContext(ctx, `INSERT INTO resolver_copy_holders(id, holders) VALUES (1, ?) ON CONFLICT(id) DO UPDATE SET holders=excluded.holders`, string(encoded))
	}
	if err != nil {
		s.log.Warn("save the accounts that failures speak for", "err", err)
	}
}

// copyKeys are the names a kept copy is known by.
func (s *Service) copyKeys(ctx context.Context, content string) ([]string, error) {
	keys := []string{content}
	s.mu.RLock()
	for id, link := range s.contentByRelease {
		if link.contentID == content {
			keys = append(keys, id)
			keys = appendUniqueKey(keys, link.preFetchID)
		}
	}
	s.mu.RUnlock()
	if s.db == nil {
		return keys, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT release_id,prefetch_id FROM resolver_content_links WHERE content_id=?`, content)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, upload string
		if err := rows.Scan(&id, &upload); err != nil {
			return nil, err
		}
		keys = appendUniqueKey(keys, id)
		keys = appendUniqueKey(keys, storedUploadID(upload))
	}
	return keys, rows.Err()
}
