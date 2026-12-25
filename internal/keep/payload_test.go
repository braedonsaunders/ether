package keep

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

func TestBindingFileProof(t *testing.T) {
	b := Binding{FilePath: "movie", FileSize: 8}
	key := vault.TorrentKey(hashA)
	for _, tc := range []struct {
		name  string
		files []vault.TorrentFile
		ok    bool
	}{
		{"file", []vault.TorrentFile{{Path: "movie", Size: 8}}, true},
		{"different path", []vault.TorrentFile{{Path: "other", Size: 8}}, false},
		{"wrong size", []vault.TorrentFile{{Path: "movie", Size: 7}}, false},
		{"ambiguous", []vault.TorrentFile{{Path: "movie", Size: 8}, {Path: "movie", Size: 1}}, false},
		{"empty", nil, false},
	} {
		rec := &vault.Record{Kind: vault.KindTorrent, Key: key, Torrent: &vault.Torrent{InfoHash: hashA, Files: tc.files}}
		if b.CoveredBy(rec, key) != tc.ok || b.CoveredBy(rec, vault.TorrentKey(hashB)) {
			t.Error(tc.name)
		}
		doc := &nzb.NZB{Files: []*nzb.File{{Segments: []nzb.Segment{{Number: 1, MessageID: "a@a"}}}}}
		posting := &vault.Record{Kind: vault.KindUsenet, Key: vault.ContentKey(doc), NZB: doc, Layout: &vault.Layout{}}
		for _, f := range tc.files {
			posting.Layout.Members = append(posting.Layout.Members, vault.Member{Name: f.Path, Size: f.Size})
		}
		if b.CoveredBy(posting, posting.Key) != tc.ok || b.CoveredBy(posting, key) {
			t.Error("NZB:", tc.name)
		}
		if posting.Layout = nil; b.CoveredBy(posting, posting.Key) {
			t.Error("NZB without a layout:", tc.name)
		}
	}
}

func TestBindingUpgrade(t *testing.T) {
	ctx := t.Context()
	db := must(store.OpenMemory(store.WithMigrationCeiling(ctx, map[string]int{"keep": 14})))
	defer db.Close()
	s := fixedStore(db)
	k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner))
	h := must(s.PutHold(ctx, Hold{Protocol: core.ProtocolTorrent, ContentKey: hashA, ReleaseID: "another file"}))
	must(db.ExecContext(ctx, "UPDATE keep_bindings SET hold_id=?,file_path='film',file_size=42 WHERE keep_id=?", h.ID, k.ID))
	check(t, store.Migrate(ctx, db))
	b := must(s.Bindings(ctx, k.ID))[0]
	var empty bool
	check(t, db.QueryRowContext(ctx, "SELECT payload_crc IS NULL FROM keep_bindings WHERE keep_id=?", k.ID).Scan(&empty))
	if b.ReleaseID != "" || !empty || b.FilePath != "film" || b.FileSize != 42 {
		t.Fatal(b)
	}
}
