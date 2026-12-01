package core

import (
	"context"
	"slices"
	"testing"
)

// A private copy is noted lower-cased, fallbacks included, in the record
// and every parent; a public copy and a copy with no hash are not, and a
// detached search carrying the gather notes to the same record.
func TestPrivateHashesNoteToParents(t *testing.T) {
	outer, top := WithPrivateHashes(context.Background())
	gctx, gather, owner := WithSearchGather(outer)
	qctx, query := WithPrivateHashes(gctx)
	public := Release{InfoHash: "BBBB"}
	public.Fallbacks = []Release{{InfoHash: "CCCC", Private: true}, {Private: true}}
	NotePrivate(qctx, []Release{{InfoHash: "AAAA", Private: true}, public})
	want := []string{"aaaa", "cccc"}
	for name, got := range map[string][]string{"query": query.Hashes(), "gather": gather.PrivateHashes(), "outer": top.Hashes()} {
		if !owner || !slices.Equal(got, want) {
			t.Fatalf("%s: %v, want %v", name, got, want)
		}
	}
	NotePrivateHashes(CarrySearchGather(context.Background(), gctx), []string{"DDDD"})
	if got := gather.PrivateHashes(); !slices.Equal(got, []string{"aaaa", "cccc", "dddd"}) || len(query.Hashes()) != 2 {
		t.Fatalf("carried note: gather %v, query %v", got, query.Hashes())
	}
	NotePrivate(context.Background(), []Release{{InfoHash: "EEEE", Private: true}}) // no record: no-op
	if (*SearchGather)(nil).PrivateHashes() != nil || (*PrivateHashes)(nil).Hashes() != nil {
		t.Fatal("nil records hold hashes")
	}
}
