package vault

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/store"
)

// Storing a new record, removing it, and each health write it stores is reported
// to HealthChanged on this node, as the health invalidation is; a write that stores nothing is not.
func TestHealthChangedReportsStoredChanges(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	var got []Key
	s, err := Open(ctx, Options{Dir: t.TempDir(), DB: store.OpenTest(t), HealthChanged: func(k Key) {
		mu.Lock()
		got = append(got, k)
		mu.Unlock()
	}})
	if err != nil {
		t.Fatal(err)
	}
	k, err := s.Put(ctx, PutRequest{Torrent: &Torrent{
		InfoHash: "0123456789abcdef0123456789abcdef01234567",
		Magnet:   "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567",
	}})
	if err != nil {
		t.Fatal(err)
	}
	put := func() {
		t.Helper()
		if _, err := s.Put(ctx, PutRequest{Torrent: &Torrent{
			InfoHash: "0123456789abcdef0123456789abcdef01234567",
			Magnet:   "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567",
		}}); err != nil {
			t.Fatal(err)
		}
	}
	put() // as it is stored: nothing to tell
	for _, h := range []Health{HealthDead, HealthOK} {
		if err := s.MarkHealth(ctx, k, h); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.MarkHealth(ctx, Key("bt:ffffffffffffffffffffffffffffffffffffffff"), HealthDead); err == nil {
		t.Fatal("a missing record took a health write")
	}
	if err := s.Purge(ctx, k); err != nil {
		t.Fatal(err)
	}
	put()
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(got, []Key{k, k, k, k, k}) {
		t.Fatalf("reported %v, want the first store, two health writes, the removal and the store after it of %s", got, k)
	}
}

// A record stored after its removal is told to the other servers; one stored
// again as it is, is not.
func TestStoredRecordIsTold(t *testing.T) {
	ctx := t.Context()
	lib, err := Open(ctx, Options{Dir: t.TempDir(), DB: store.OpenTest(t)})
	if err != nil {
		t.Fatal(err)
	}
	hub := clusterbus.NewHub()
	var mu sync.Mutex
	told := 0
	defer hub.Node("b").Subscribe("invalidate:vault", func([]byte) { mu.Lock(); told++; mu.Unlock() })()
	s, stop := WithCluster(ctx, lib.(ReplicaStore), hub.Node("a"), nil, nil)
	defer stop()
	want := func(when string, n int) {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		if told != n {
			t.Errorf("%s: told %d times, want %d", when, told, n)
		}
	}
	put := func() (k Key) {
		t.Helper()
		k, err := s.Put(ctx, PutRequest{Torrent: &Torrent{InfoHash: "0123456789abcdef0123456789abcdef01234567", Files: []TorrentFile{{Path: "film", Size: 9}}}})
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	k := put()
	want("new", 1)
	put()
	want("as it is", 1)
	if err := s.Purge(ctx, k); err != nil {
		t.Fatal(err)
	}
	want("removed", 2)
	put()
	want("stored after its removal", 3)
}
