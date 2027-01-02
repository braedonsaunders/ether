package availability

import (
	"cmp"
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/store"
)

// seenAgainRest is how old the stored time of a copy may be that a feed lists again. A
// feed lists the same copies with every poll, a pack belongs to every episode of its
// season, and the time stands in several indexes: written each time it was most of what a
// server at rest wrote. The feed of an indexer with a daily limit is read about once an
// hour, so an hour's rest would save nothing there. Whoever orders or keeps copies by
// that time bears six.
const seenAgainRest = 6 * time.Hour

// materialDigest is the part of a stored digest that says which copy it is. Behind it
// stands everything a source said, also how often the copy was fetched, and that changes
// all the time.
func materialDigest(digest string) string {
	const length = 64 + 1
	if len(digest) < length {
		return digest
	}
	return digest[:length]
}

type seenCopyRow struct {
	generation, title, name, protocol, digest, identity string
	seen                                                int64
}

func (s *Service) seenLately(at int64) bool {
	return at > s.now().Add(-seenAgainRest).Unix() && at <= s.now().Unix()
}

// seenCopies reads what is stored of a source's copies, by copy and title.
func (s *Service) seenCopies(ctx context.Context, source string, ids []string) (map[string]seenCopyRow, error) {
	out := map[string]seenCopyRow{}
	for chunk := range store.Chunks(ids, 200) {
		args := []any{source}
		for _, id := range chunk {
			args = append(args, id)
		}
		rows, err := s.db.QueryContext(ctx, `SELECT id,rating_key,generation,title,name,protocol,policy_digest,check_identity,last_seen FROM availability_releases
 WHERE source_id=? AND id IN (`+store.Placeholders(len(chunk))+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			var key core.RatingKey
			var row seenCopyRow
			if err := rows.Scan(&id, &key, &row.generation, &row.title, &row.name, &row.protocol, &row.digest, &row.identity, &row.seen); err != nil {
				rows.Close()
				return nil, err
			}
			out[observationKey(id, key, source)] = row
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// sameCopy reports a stored copy that a source has listed again within that rest with
// nothing new to say.
func (s *Service) sameCopy(stored map[string]seenCopyRow, f core.ReleaseFeed, t core.Title, r core.Release) bool {
	row, ok := stored[observationKey(r.ID, t.Key, f.ID)]
	if r.Info.Title == "" && r.Name != "" {
		r.Info = releaseparse.Parse(r.Name) // as it is stored
	}
	return ok && s.seenLately(row.seen) && row.generation == f.Generation && row.title == t.Title && row.name == r.Name &&
		row.protocol == cmp.Or(r.Protocol, f.Protocol) && row.identity == releaseCheckIdentity(r, f.Protocol) &&
		materialDigest(row.digest) == materialDigest(observationDigest(r))
}

type seenItemRow struct {
	generation, title, digest string
	seen                      int64
	searched                  bool // only a cached search brought it
	keys                      int  // the rules its keys were made by, 0 for none
}

// seenItems reads what is stored of a feed's items. searched and keys are there with
// kinds, once an upgrade has built their columns (FedRows).
func (s *Service) seenItems(ctx context.Context, source string, ids []string, kinds bool) (map[string]seenItemRow, error) {
	out := map[string]seenItemRow{}
	if len(ids) == 0 {
		return out, nil
	}
	args := []any{source}
	for _, id := range ids {
		args = append(args, id)
	}
	columns := `,0,0`
	if kinds {
		columns = `,feed_searched,feed_keys`
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id,generation,match_title,policy_digest,seen_at`+columns+` FROM availability_feed_items WHERE source_id=? AND id IN (`+store.Placeholders(len(ids))+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var row seenItemRow
		if err := rows.Scan(&id, &row.generation, &row.title, &row.digest, &row.seen, &row.searched, &row.keys); err != nil {
			return nil, err
		}
		out[id] = row
	}
	return out, rows.Err()
}
