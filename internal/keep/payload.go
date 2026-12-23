package keep

import (
	"context"
	"database/sql"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// torrentProof lives only between reading the file and publishing the
// binding. The transaction compares it with the locked descriptor.
type torrentProof struct {
	key, path string
	size, crc int64
}

// CoveredBy requires one unambiguous match for the bound file.
func (b Binding) CoveredBy(rec *vault.Record, key vault.Key) bool {
	if rec == nil || rec.Key != key || rec.Kind != vault.KindTorrent || rec.Torrent == nil || !validHash(rec.Torrent.InfoHash) || vault.TorrentKey(rec.Torrent.InfoHash) != key || b.FilePath == "" || strings.Contains(b.FilePath, "://") || b.FileSize <= 0 {
		return false
	}
	found := false
	for _, f := range rec.Torrent.Files {
		if f.Path != b.FilePath {
			continue
		}
		if found || f.Size != b.FileSize {
			return false
		}
		found = true
	}
	return found
}

// VerifyTorrent reads outside the publishing transaction. A missing
// frame leaves no evidence, even if the index row survived a restore.
func (b *Binding) VerifyTorrent(ctx context.Context, v vault.Store, key vault.Key) bool {
	return VerifyTorrent(ctx, v, key, b)
}

// VerifyTorrent is Binding.VerifyTorrent for files of one record, which it
// reads once. All of them have to be in it.
func VerifyTorrent(ctx context.Context, v vault.Store, key vault.Key, bs ...*Binding) bool {
	rec, crc, err := vault.ReadTorrentFrame(ctx, v, key)
	all := err == nil
	for _, b := range bs {
		if b.proof = nil; all && b.CoveredBy(rec, key) {
			b.proof = &torrentProof{string(key), b.FilePath, b.FileSize, crc}
		} else {
			all = false
		}
	}
	return all
}

// CarryProofs keeps the bindings on torrent record key proven when the
// record was rewritten: each one proven by the former frame (its checksum)
// whose exact path and size the present frame still covers is proven by the
// present one. Every other binding stays as it is, unproven. The writer
// calls it right after its write; a record rewritten once more meanwhile, or
// a crash in between, leaves the bindings to proof renewal.
func (s *Store) CarryProofs(ctx context.Context, v vault.Store, key vault.Key, former int64) error {
	rec, crc, err := vault.ReadTorrentFrame(ctx, v, key)
	if err != nil || crc == former {
		return err
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		st := s.WithTx(tx)
		lock := store.ForUpdate(store.DialectOf(s.pool))
		rows, err := tx.QueryContext(ctx, `SELECT keep_id,title_key,file_path,file_size FROM keep_bindings
 WHERE hold_id IN (SELECT id FROM keep_holds WHERE protocol=? AND content_key=? AND vault_key=?) AND payload_crc=? ORDER BY keep_id,title_key`+lock,
			core.ProtocolTorrent, rec.Torrent.InfoHash, key, former)
		if err != nil {
			return err
		}
		defer rows.Close()
		var covered []Binding
		for rows.Next() {
			var b Binding
			if err := rows.Scan(&b.KeepID, &b.TitleKey, &b.FilePath, &b.FileSize); err != nil {
				return err
			}
			if b.CoveredBy(rec, key) {
				covered = append(covered, b)
			}
		}
		if err := rows.Err(); err != nil || len(covered) == 0 {
			return err
		}
		var live int64
		if err := tx.QueryRowContext(ctx, `SELECT crc FROM vault_releases WHERE key=?`+lock, key).Scan(&live); err != nil {
			return err
		}
		if live != crc {
			return ErrStale
		}
		for _, b := range covered {
			// The choice is the same: its revision stays.
			if err := changed(tx.ExecContext(ctx, `UPDATE keep_bindings SET payload_crc=? WHERE keep_id=? AND title_key=? AND payload_crc=?`, crc, b.KeepID, b.TitleKey, former)); err != nil {
				return err
			}
			if err := st.evidence(ctx, tx, EvidenceKeep(b.KeepID)); err != nil {
				return err
			}
		}
		return nil
	})
}
