package catalog

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The log names the job that has the writer's turn, not the helper that took it.
func TestWriterIsNamedAfterItsJob(t *testing.T) {
	// Only a database in a file has the queue.
	db, err := store.OpenPath(t.Context(), filepath.Join(t.TempDir(), "ether.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c, err := New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	store.RecordWriteGateHoldSamples(true)
	defer store.RecordWriteGateHoldSamples(false)
	if err := c.upsertMany(t.Context(), []core.Title{{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Film", Released: time.Unix(1, 0)}}, upsertOpts{browsable: true}); err != nil {
		t.Fatal(err)
	}
	named := false
	for holder := range store.WriteGateHoldSamples() {
		t.Log(holder)
		named = named || strings.HasSuffix(holder, ".TestWriterIsNamedAfterItsJob")
	}
	if !named {
		t.Fatal("the job is not named")
	}
}
