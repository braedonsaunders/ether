package app

import (
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

// The recorder asks for the secrets on every request, so an unchanged config
// must not be encoded again, and a saved credential must be hidden at once.
func TestSavedSecretsFollowTheConfig(t *testing.T) {
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	set := func(key string) {
		t.Helper()
		if err := cfg.Update(func(c *config.Config) error { c.Catalog.TMDBKey = key; return nil }); err != nil {
			t.Fatal(err)
		}
	}
	var saved savedSecrets
	for _, key := range []string{"first-saved-key", "second-saved-key"} {
		set(key)
		if got := saved.of(cfg.Get()); !slices.Contains(got, key) {
			t.Fatalf("secrets %q miss the saved key %q", got, key)
		}
	}
	if got := saved.of(cfg.Get()); slices.Contains(got, "first-saved-key") {
		t.Fatal("a replaced key is still listed")
	}
	if n := testing.AllocsPerRun(100, func() { saved.of(cfg.Get()) }); n != 0 {
		t.Fatalf("an unchanged config cost %v allocations", n)
	}
	first := append(saved.of(cfg.Get()), "one caller's")
	if second := append(saved.of(cfg.Get()), "another's"); first[len(first)-1] != "one caller's" {
		t.Fatalf("callers share memory: %q %q", first, second)
	}
}

// Requests read the list while a save replaces the config. Each must see the
// credentials of the snapshot it holds, and appending must not reach another's.
func TestSavedSecretsDuringSaves(t *testing.T) {
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var saved savedSecrets
	var readers sync.WaitGroup
	done := make(chan struct{})
	for range 8 {
		readers.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
				}
				snapshot := cfg.Get()
				got := withEnvSecrets(append(saved.of(snapshot), "a caller's own"))
				if key := snapshot.Catalog.TMDBKey; key != "" && !slices.Contains(got, key) {
					t.Errorf("secrets miss the snapshot's key %q", key)
					return
				}
			}
		})
	}
	for i := range 20 {
		if err := cfg.Update(func(c *config.Config) error { c.Catalog.TMDBKey = fmt.Sprintf("saved-key-%d", i); return nil }); err != nil {
			t.Error(err)
			break
		}
	}
	close(done)
	readers.Wait()
}

func BenchmarkSupportSecrets(b *testing.B) {
	cfg, err := config.Open(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	b.Run("each request", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			supportSecrets(cfg.Read())
		}
	})
	b.Run("kept", func(b *testing.B) {
		b.ReportAllocs()
		var saved savedSecrets
		for b.Loop() {
			withEnvSecrets(saved.of(cfg.Get()))
		}
	})
}
