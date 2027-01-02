package vault

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A server that becomes a cluster gets a member's name. The files it kept while on its
// own are still its files: it opens them, the others can ask it for them, and
// compaction leaves them where they are.
func TestAServerThatBecomesAClusterKeepsItsFiles(t *testing.T) {
	for name, fetchedAgain := range map[string]bool{"as it was": false, "after another server fetched it again": true} {
		t.Run(name, func(t *testing.T) {
			ctx, dir, db := t.Context(), t.TempDir(), store.OpenTest(t)
			open := func(dir, node string) *library {
				t.Helper()
				s, err := Open(ctx, Options{Dir: dir, DB: db, NodeID: node})
				if err != nil {
					t.Fatal(err)
				}
				return s.(*library)
			}
			put := PutRequest{NZB: []byte(fixture), Release: core.Release{IndexerID: "ix", ID: "r", Name: "The.Matrix.1999.2160p.mkv"}}
			key, err := open(dir, AloneNode).Put(ctx, put)
			if err != nil {
				t.Fatal(err)
			}
			if fetchedAgain {
				if _, err := open(t.TempDir(), "member-2").Put(ctx, put); err != nil {
					t.Fatal(err)
				}
			}
			member := open(dir, "member-1")
			if holders, err := member.Holders(ctx, key); err != nil || !slices.Contains(holders, "member-1") || slices.Contains(holders, AloneNode) {
				t.Errorf("holders %q %v", holders, err)
			}
			if err := member.Compact(ctx); err != nil {
				t.Fatal(err)
			}
			// After the other fetch this server's file is its own copy of the record.
			read := member.Get
			if fetchedAgain {
				read = member.ownCopy
			}
			if _, err := read(ctx, key); err != nil {
				t.Errorf("read: %v", err)
			}
			if packs, _ := filepath.Glob(filepath.Join(dir, "packs", "*", "*.pack")); len(packs) == 0 {
				t.Error("compaction deleted the pack with the server's file")
			}
		})
	}
}
