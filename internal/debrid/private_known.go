package debrid

import (
	"context"
	"strings"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/core"
)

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
