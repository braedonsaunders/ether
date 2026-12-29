package vault

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Another server has the files and counts as live, but nothing gets through to it. One
// Play waits for it, and the next ones, of any release, go on without it for a while. A
// server that answers that it doesn't have a file is asked for the next one.
func TestASilentServerIsAskedOnce(t *testing.T) {
	for _, tc := range []struct {
		answer error
		asked  int
	}{{ErrPeerSilent, 1}, {context.DeadlineExceeded, 1}, {ErrPayloadMissing, 6}, {errors.New("connection refused"), 6}} {
		t.Run(tc.answer.Error(), func(t *testing.T) {
			ctx, dir := t.Context(), t.TempDir()
			local, err := Open(ctx, Options{Dir: dir, DB: store.OpenTest(t), NodeID: "a"})
			if err != nil {
				t.Fatal(err)
			}
			lib := local.(*library)
			asked := 0
			wrapped, closeCluster := WithCluster(ctx, lib, clusterbus.NewHub().Node("a"), nil, nil)
			t.Cleanup(closeCluster)
			s := wrapped.(*clusteredStore)
			s.peer = func(_ context.Context, id string, _ Key, _ []byte) ([]byte, error) {
				if asked++; id != "b" {
					t.Errorf("asked %q", id)
				}
				return nil, tc.answer
			}
			var keys []Key
			for i := range 3 {
				key, err := lib.Put(ctx, PutRequest{NZB: []byte(strings.ReplaceAll(fixture, "aa@a", fmt.Sprintf("aa%d@a", i))), Release: core.Release{IndexerID: "ix", ID: fmt.Sprint("r", i), Name: "The.Matrix.1999.2160p.mkv"}})
				if err != nil {
					t.Fatal(err)
				}
				keys = append(keys, key)
			}
			if _, err := lib.DB.ExecContext(ctx, `UPDATE vault_releases SET holders='b'`); err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(filepath.Join(dir, "packs")); err != nil {
				t.Fatal(err)
			}
			lib.DropCache()
			for range 2 {
				for _, key := range keys {
					if _, err := s.Get(ctx, key); !errors.Is(err, ErrPayloadMissing) {
						t.Fatalf("read: %v, want %v", err, ErrPayloadMissing)
					}
				}
			}
			if tc.asked == 1 { // whoever had no time left says nothing about the other server
				s.silent["b"] = time.Time{}
				late, cancel := context.WithCancel(ctx)
				answer := s.peer
				s.peer = func(ctx context.Context, id string, k Key, b []byte) ([]byte, error) {
					cancel()
					return answer(ctx, id, k, b)
				}
				_, _ = s.Get(late, keys[0])
				if asked--; s.rests("b") {
					t.Fatal("left alone because the asker had no time")
				}
				s.peer = answer
				_, _ = s.Get(ctx, keys[0])
				asked--
			}
			if asked != tc.asked {
				t.Fatalf("asked %d times, want %d", asked, tc.asked)
			}
			if tc.asked == 1 {
				if left := time.Until(s.silent["b"]); left <= 0 || left > peerRest {
					t.Fatalf("left alone for %v", left)
				}
				s.silent["b"] = time.Now()
				if _, err := s.Get(ctx, keys[0]); !errors.Is(err, ErrPayloadMissing) || asked != 2 {
					t.Fatalf("after the rest: %v, asked %d times, want 2", err, asked)
				}
			}
		})
	}
}

// Two servers on one database that can't reach each other play the same release in turn.
// Each download has another date in its head, and each Play stores what it learned. A
// server that has downloaded the file once goes on reading its own.
func TestEachServerKeepsItsOwnFile(t *testing.T) {
	ctx, db := t.Context(), store.OpenTest(t)
	dirs, servers := map[string]string{}, map[string]*clusteredStore{}
	hub := clusterbus.NewHub()
	for _, id := range []string{"a", "b"} {
		dirs[id] = t.TempDir()
		local, err := Open(ctx, Options{Dir: dirs[id], DB: db, NodeID: id})
		if err != nil {
			t.Fatal(err)
		}
		wrapped, closeCluster := WithCluster(ctx, local.(*library), hub.Node(id), nil, nil)
		t.Cleanup(closeCluster)
		servers[id] = wrapped.(*clusteredStore)
		servers[id].peer = func(context.Context, string, Key, []byte) ([]byte, error) { return nil, ErrPeerSilent }
	}
	downloads, key := 0, Key("")
	play := func(id string) {
		t.Helper()
		if key != "" {
			record, err := servers[id].Get(ctx, key)
			if err == nil && len(record.XML) > 0 {
				if err := servers[id].SetLayout(ctx, key, Layout{Container: "raw", FirstArticles: map[int][]byte{0: fmt.Appendf(nil, "%s %d", id, downloads)}}); err != nil {
					t.Fatal(err)
				}
				return
			}
			if !errors.Is(err, ErrPayloadMissing) {
				t.Fatalf("%s reads: %v", id, err)
			}
		}
		downloads++
		head := fmt.Sprintf(`<nzb><head><meta type="date">day %d</meta></head>`, downloads)
		got, err := servers[id].Put(ctx, PutRequest{NZB: []byte(strings.Replace(fixture, "<nzb>", head, 1)), Release: core.Release{IndexerID: "ix", ID: "r1", Name: "The.Matrix.1999.2160p.mkv"}})
		if err != nil || key != "" && got != key {
			t.Fatalf("%s stores: %q %v, want %q", id, got, err, key)
		}
		key = got
	}
	for range 3 {
		for _, id := range []string{"a", "a", "b", "b"} {
			play(id)
			for _, s := range servers {
				if err := s.Compact(ctx); err != nil {
					t.Fatal(err)
				}
				s.DropCache()
			}
		}
	}
	if downloads != 2 {
		t.Fatalf("%d downloads, want one for each server", downloads)
	}
	if err := os.RemoveAll(filepath.Join(dirs["a"], "packs")); err != nil {
		t.Fatal(err)
	}
	servers["a"].DropCache()
	play("a")
	play("b")
	play("a")
	if downloads != 3 {
		t.Fatalf("%d downloads after a lost its folder, want one more", downloads)
	}
}
