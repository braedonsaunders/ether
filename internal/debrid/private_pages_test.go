package debrid

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Every stored private descriptor is noted, on whatever page it is, and a
// service without a database has none.
func TestStoredPrivatePages(t *testing.T) {
	hash := func(i int) string { return fmt.Sprintf("%040x", i+1) }
	for _, n := range []int{0, 1, storedPage, storedPage + 1, 2*storedPage + 3} {
		db := store.OpenTest(t)
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		for i := range n {
			body := string(Payload{InfoHash: hash(i), Size: 1, Private: i%2 == 0}.Encode())
			if _, err := tx.Exec(`INSERT INTO debrid_payloads(release_key,payload,updated_at) VALUES(?,?,1)`, fmt.Sprintf("%07d", (i*7919)%1000003), body); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		core.ForgetPrivateHashes()
		t.Cleanup(core.ForgetPrivateHashes)
		s := &Service{db: db}
		if err := s.NoteStoredPrivate(t.Context()); err != nil {
			t.Fatal(err)
		}
		for i := range n {
			if got := core.PrivateHashSeen(hash(i)); got != (i%2 == 0) {
				t.Fatalf("row %d of %d: private %t", i, n, got)
			}
		}
	}
	core.ForgetPrivateHashes()
	// What the feeds stored counts too, and an answer that fails is one.
	stored := &Service{opts: Options{StoredPrivates: func(_ context.Context, hashes []string) (map[string]bool, error) {
		if len(hashes) > 2 {
			return nil, errCleanupTest
		}
		return map[string]bool{hashes[1]: true}, nil
	}}}
	if got, err := stored.PrivateHashes(t.Context(), []string{hash(0), strings.ToUpper(hash(1))}); err != nil || len(got) != 1 || !got[hash(1)] {
		t.Fatal(got, err)
	}
	if _, err := stored.PrivateHashes(t.Context(), []string{hash(0), hash(1), hash(2)}); !errors.Is(err, errCleanupTest) {
		t.Fatal(err)
	}
	s := &Service{}
	if err := s.NoteStoredPrivate(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, err := s.PrivateHashes(t.Context(), []string{hash(0)}); err != nil || len(got) != 0 {
		t.Fatal(got, err)
	}
}
