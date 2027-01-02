package personalize

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestNetworkPageLayoutRows(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	members := make([]core.Title, 0, minRowItems+2)
	for i := range minRowItems {
		members = append(members, core.Title{
			Key:       core.RatingKey(100 + i),
			Type:      core.TypeShow,
			Title:     "Drama Show",
			Released:  now.AddDate(0, -2, -i),
			Rating:    8.5,
			VoteCount: 1000,
			Genres:    []string{"Drama"},
		})
	}
	members = append(members,
		core.Title{
			Key:       201,
			Type:      core.TypeShow,
			Title:     "The Jinx",
			Released:  now.AddDate(-3, 0, 0),
			Rating:    8.2,
			VoteCount: 900,
			Genres:    []string{"Documentary", "Crime"},
		},
		core.Title{
			Key:       202,
			Type:      core.TypeShow,
			Title:     "Hacks",
			Released:  now.AddDate(-2, 0, 0),
			Rating:    6.4,
			VoteCount: 20,
			Genres:    []string{"Comedy"},
		},
	)

	eng := &Engine{loc: time.UTC}
	rows := eng.CollectionRows(context.Background(), networkPageLayout("HBO Max"), now, members, nil)

	got := make(map[string]core.HomeRow, len(rows))
	for _, r := range rows {
		got[r.HubID] = r
	}
	if got["network-trending"].Title != "Trending on HBO Max" || len(got["network-trending"].Items) != len(members) {
		t.Fatalf("unexpected trending row: %+v", got["network-trending"])
	}
	for _, id := range []string{"network-trending", "network-latest", "network-acclaimed", "network-drama"} {
		if got[id].Hub.TitleMessage == nil {
			t.Fatalf("expected TitleMessage on built-in row %s", id)
		}
	}
	if len(got["network-latest"].Items) != minRowItems {
		t.Fatalf("expected %d recent shows in network-latest, got %d", minRowItems, len(got["network-latest"].Items))
	}
	if len(got["network-acclaimed"].Items) != minRowItems+1 {
		t.Fatalf("expected %d acclaimed shows in network-acclaimed, got %d", minRowItems+1, len(got["network-acclaimed"].Items))
	}
	if len(got["network-drama"].Items) != minRowItems {
		t.Fatalf("expected %d drama shows in network-drama, got %d", minRowItems, len(got["network-drama"].Items))
	}
	for _, sparse := range []string{"network-docs", "network-comedy", "network-scifi", "network-crime"} {
		if _, exists := got[sparse]; exists {
			t.Fatalf("expected sparse network row %s (< %d items) to be omitted", sparse, minRowItems)
		}
	}

	// A small network only gets the trending row instead of repeating itself.
	small := eng.CollectionRows(context.Background(), networkPageLayout("Tiny TV"), now, members[:3], nil)
	if len(small) != 1 || small[0].HubID != "network-trending" {
		t.Fatalf("expected only network-trending for small network, got %+v", small)
	}

	// Custom collection pages keep single-item rows and literal names.
	custom := eng.CollectionRows(context.Background(), &core.CollectionPageLayout{Rows: []core.CollectionPageRow{
		{ID: "custom-comedy", Name: "Comedy", Source: core.RowSource{Kind: collectionGenre, Params: map[string]string{"genre": "Comedy", "media": "all"}}},
	}}, now, members, nil)
	if len(custom) != 1 || custom[0].Hub.TitleMessage != nil {
		t.Fatalf("expected custom collection row to preserve single item and literal name without TitleMessage, got %+v", custom)
	}
}
