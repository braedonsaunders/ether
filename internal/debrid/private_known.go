package debrid

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// PrivateHashes says which of hashes Ether knows as private: a source this
// process saw (core.PrivateHashSeen), the record of the content, or what the
// feeds stored (Options.StoredPrivates). A hash it leaves out is not known to
// be public.
func (s *Service) PrivateHashes(ctx context.Context, hashes []string) (map[string]bool, error) {
	out := map[string]bool{}
	if s.opts.StoredPrivates != nil {
		asked := make([]string, len(hashes))
		for i, hash := range hashes {
			asked[i] = torrentKey(hash)
		}
		stored, err := s.opts.StoredPrivates(ctx, asked)
		if err != nil {
			return nil, err
		}
		for hash, private := range stored {
			if private {
				out[hash] = true
			}
		}
	}
	for chunk := range store.Chunks(hashes, 128) {
		var args []any
		for _, hash := range chunk {
			for _, spelled := range hashSpellings(hash) {
				if core.PrivateHashSeen(spelled) {
					out[torrentKey(hash)] = true
				}
				args = append(args, "bt:"+spelled)
			}
		}
		if s.db == nil {
			continue
		}
		if err := s.readStored(ctx, func(rows *sql.Rows) error {
			var key string
			if err := rows.Scan(&key); err != nil {
				return err
			}
			out[torrentKey(strings.TrimPrefix(key, "bt:"))] = true
			return nil
		}, privateVaultSQL(len(args)), args...); err != nil {
			return nil, err
		}
	}
	return out, nil
}

var errStoredRows = errors.New("debrid: more stored records than an account can hold")

// readStored scans every row of query; more rows than an account can hold
// are an error instead of being cut.
func (s *Service) readStored(ctx context.Context, scan func(*sql.Rows) error, query string, args ...any) error {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for n := 1; rows.Next(); n++ {
		if n > rdListMaxRows {
			return errStoredRows
		}
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

func privateVaultSQL(n int) string {
	return `SELECT key FROM vault_releases WHERE key IN (` + store.Placeholders(n) + `) AND private=1`
}

// storedPage is how many stored descriptors NoteStoredPrivate reads at once.
const storedPage = 1000

// NoteStoredPrivate notes every torrent the descriptors stored for playback
// call private (core.PrivateHashSeen), whatever release and however old. A
// descriptor names its torrent only inside, so this reads the whole table,
// a page at a time: once before a run of adds, never per add. What is
// stored later is noted as it is stored (savePayload), and another
// server's is found by StoredPrivate.
func (s *Service) NoteStoredPrivate(ctx context.Context) error {
	if s.db == nil {
		return nil
	}
	for after, n := "", storedPage; n == storedPage; {
		var err error
		if after, n, err = s.noteStoredPage(ctx, after); err != nil {
			return err
		}
	}
	return nil
}

// noteStoredPage notes the page of descriptors after key after, and
// returns its last key and how many rows it had.
func (s *Service) noteStoredPage(ctx context.Context, after string) (last string, n int, err error) {
	rows, err := s.db.QueryContext(ctx, `SELECT release_key, CASE WHEN payload LIKE '%"private":true%' THEN payload ELSE '' END
FROM debrid_payloads WHERE release_key>? ORDER BY release_key LIMIT ?`, after, storedPage)
	if err != nil {
		return "", 0, err
	}
	defer rows.Close()
	var hashes []string
	for ; rows.Next(); n++ {
		var raw string
		if err := rows.Scan(&last, &raw); err != nil {
			return "", 0, err
		}
		if raw == "" {
			continue
		}
		if p, err := DecodePayload([]byte(raw)); err == nil && p.Private && p.InfoHash != "" {
			hashes = append(hashes, p.InfoHash)
		}
	}
	core.NotePrivateHashes(ctx, hashes)
	return last, n, rows.Err()
}

// StoredPrivate reports that a descriptor stored for playing release
// releaseID says torrent hash is private; the hash then counts as private
// in this process too (core.PrivateHashSeen). It outlives a restart, which
// what a source showed this process does not. Only that release's rows are
// read, of any file, viewer and age, so it is cheap enough to ask before
// every add and file selection. False without a releaseID.
func (s *Service) StoredPrivate(ctx context.Context, hash, releaseID string) (bool, error) {
	if s.db == nil || hash == "" || releaseID == "" {
		return false, nil
	}
	// payloadKey is the release ID, alone or with "|" and what was played.
	// The keys of a hexadecimal ID lie between it and the next one, whatever
	// place the database's collation gives the "|". Any other ID has no such
	// range and is compared as it is.
	where, args := `release_key=? OR substr(release_key,1,?)=?`, []any{releaseID, utf8.RuneCountInString(releaseID) + 1, releaseID + "|"}
	if last := len(releaseID) - 1; strings.Trim(releaseID, "0123456789abcdef") == "" {
		next := releaseID[last] + 1
		if releaseID[last] == '9' {
			next = 'a'
		}
		where, args = `release_key>=? AND release_key<?`, []any{releaseID, releaseID[:last] + string(rune(next))}
	}
	rows, err := s.db.QueryContext(ctx, `SELECT release_key, payload FROM debrid_payloads
WHERE (`+where+`) AND payload LIKE '%"private":true%'`, args...)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	private := false
	for rows.Next() {
		var key, raw string
		if err := rows.Scan(&key, &raw); err != nil {
			return false, err
		}
		if key != releaseID && !strings.HasPrefix(key, releaseID+"|") {
			continue
		}
		if p, err := DecodePayload([]byte(raw)); err == nil && p.Private && strings.EqualFold(p.InfoHash, hash) {
			private = true
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	if private {
		core.NotePrivateHashes(ctx, []string{strings.ToLower(hash)})
	}
	return private, nil
}
