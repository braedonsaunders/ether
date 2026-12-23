package keep

import (
	"context"
	"strings"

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
	b.proof = nil
	rec, crc, err := vault.ReadTorrentFrame(ctx, v, key)
	if err != nil || !b.CoveredBy(rec, key) {
		return false
	}
	b.proof = &torrentProof{string(key), b.FilePath, b.FileSize, crc}
	return true
}
