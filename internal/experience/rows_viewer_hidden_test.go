package experience

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func TestDropHiddenTitlesKeepsTheRestAndDropsEmptiedRows(t *testing.T) {
	keep, gone := core.Title{Key: 1}, core.Title{Key: 2}
	rows := []frontend.Row{
		{Kind: "trending", Items: []core.Title{keep, gone}, Entries: []frontend.RowEntry{{Title: &keep}, {Title: &gone}}},
		{Kind: "top-10", Items: []core.Title{gone}, Entries: []frontend.RowEntry{{Title: &gone}}},
		{Kind: "live", Entries: []frontend.RowEntry{{LiveChannel: &frontend.RowLiveChannel{ID: "c"}}}},
	}
	got := dropHiddenTitles(rows, map[core.RatingKey]bool{2: true})
	if len(got) != 2 || got[0].Kind != "trending" || got[1].Kind != "live" {
		t.Fatalf("rows = %+v", got)
	}
	if len(got[0].Items) != 1 || got[0].Items[0].Key != 1 || len(got[0].Entries) != 1 || got[0].Entries[0].Title.Key != 1 {
		t.Fatalf("trending = %+v", got[0])
	}
}
