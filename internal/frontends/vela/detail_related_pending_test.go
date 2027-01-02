package vela

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

type partlyPendingRows struct {
	*experience.Service
	row     frontend.Row
	pending bool
}

func (p *partlyPendingRows) SnapshotRows(ctx context.Context, _ frontend.RowRequest) ([]frontend.Row, error) {
	if p.pending {
		core.ReportIncompleteDetailRows(ctx)
	}
	return []frontend.Row{p.row}, nil
}

func TestVelaDetailSendsFinishedRowsWhileOthersArePending(t *testing.T) {
	title := core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Film", Year: 2000}
	other := core.Title{Key: core.MovieKey(2), Type: core.TypeMovie, Title: "Other", Year: 2001}
	get := func(_ context.Context, _ *core.User, key core.RatingKey) (*core.Title, error) {
		if key == other.Key {
			return &other, nil
		}
		return &title, nil
	}
	rows := &partlyPendingRows{
		Service: detailColdService(t, store.OpenTest(t), experience.ServiceDeps{
			Get:      get,
			Children: func(context.Context, *core.User, core.RatingKey) ([]core.Title, error) { return nil, nil },
		}),
		row: frontend.Row{ID: "movie.similar", Title: "Similar Movies",
			Entries: []frontend.RowEntry{{Kind: frontend.RowEntryTitle, Title: &other}}},
	}
	i := &instance{host: frontend.Host{Identity: identityFake{}, Experience: rows}}
	for _, pending := range []bool{true, false} {
		rows.pending = pending
		_, out := detailColdRead(t, i, title.Key, "", "")
		var related []struct {
			Items []json.RawMessage `json:"items"`
		}
		if err := json.Unmarshal(out["related"], &related); err != nil {
			t.Fatalf("pending=%v related=%s: %v", pending, out["related"], err)
		}
		if len(related) != 1 || len(related[0].Items) != 1 {
			t.Fatalf("pending=%v related=%s", pending, out["related"])
		}
		if got := string(out["pending"]); (got == `["related"]`) != pending {
			t.Fatalf("pending=%v reported %s", pending, got)
		}
	}
}
