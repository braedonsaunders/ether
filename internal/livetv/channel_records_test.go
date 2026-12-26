package livetv

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func bigChannel(id string) Channel {
	c := testChannel()
	c.ID, c.Items = id, nil
	for i := range 400 {
		c.Items = append(c.Items, Item{Key: core.MovieKey(int64(i + 1)), Title: fmt.Sprintf("Film %d", i), DurationMS: 5400000, Summary: strings.Repeat("Words. ", 12)})
	}
	return c
}

// One own channel of series is megabytes. The lineup, the guide and the
// background loops share one unpacked copy, and a changed channel is a new one.
func TestReadersShareAnUnpackedChannel(t *testing.T) {
	s := testService(t, Options{})
	saved, err := s.SaveChannel(t.Context(), bigChannel("big"))
	if err != nil {
		t.Fatal(err)
	}
	s.virtualGuide.mu.Lock()
	s.virtualGuide.entries = nil // as right after a start
	s.virtualGuide.mu.Unlock()
	first := func(cs []Channel, err error) *Item {
		t.Helper()
		if err != nil || len(cs) != 1 {
			t.Fatalf("channels = %d, %v", len(cs), err)
		}
		return &cs[0].Items[0]
	}
	lineup := first(s.allChannels(t.Context()))
	if own := first(s.virtualChannels(t.Context())); own != lineup {
		t.Error("a background loop unpacked the channel for itself")
	}
	byID, err := s.readChannelsByIDs(t.Context(), []string{"big"}, map[string]Channel{})
	if err != nil || &byID["big"].Items[0] != lineup {
		t.Errorf("a page unpacked the channel for itself (%v)", err)
	}
	one, err := s.Channel(t.Context(), "big")
	if err != nil || &one.Items[0] == lineup {
		t.Errorf("the channel somebody edits is the shared one (%v)", err)
	}
	saved.Items[0].Title = "Another film"
	if _, err := s.SaveChannel(t.Context(), saved); err != nil {
		t.Fatal(err)
	}
	s.virtualGuide.mu.Lock()
	s.virtualGuide.entries = nil
	s.virtualGuide.mu.Unlock()
	for name, read := range map[string]func(context.Context) ([]Channel, error){"lineup": s.allChannels, "loop": s.virtualChannels} {
		if got := first(read(t.Context())); got.Title != "Another film" {
			t.Errorf("%s after a save = %q", name, got.Title)
		}
	}
	if lineup.Title != "Film 0" {
		t.Error("a save wrote into a channel that readers hold")
	}
	if err := s.DeleteChannel(t.Context(), "big"); err != nil {
		t.Fatal(err)
	}
	if left, err := s.allChannels(t.Context()); err != nil || len(left) != 0 || len(s.records.byID) != 0 {
		t.Errorf("after the delete %d channels and %d kept records (%v)", len(left), len(s.records.byID), err)
	}
}

// Both loops ask again and again. Without a change of the lineup they must not
// read the channels again, and finding that none is personal reads none.
func TestLoopsDoNotReadUnchangedChannelsAgain(t *testing.T) {
	s := testService(t, Options{})
	for i := range 3 {
		c := bigChannel(fmt.Sprint("big", i))
		c.Number = fmt.Sprint(i + 1)
		if _, err := s.SaveChannel(t.Context(), c); err != nil {
			t.Fatal(err)
		}
	}
	s.Close() // its loops read the records that are emptied here
	s.virtualGuide.entries = nil
	s.records = channelRecords{}
	if _, err := s.channelSummaries(t.Context()); err != nil {
		t.Fatal(err)
	}
	rowsRead := func(read func(context.Context) ([]Channel, error), want int) int64 {
		t.Helper()
		ctx, stats := store.WithQueryStats(t.Context())
		got, err := read(ctx)
		if err != nil || len(got) != want {
			t.Fatalf("read %d channels, want %d (%v)", len(got), want, err)
		}
		var rows int64
		for _, statement := range stats.Statements() {
			if strings.Contains(statement.SQL, "FROM livetv_channels") {
				rows += statement.Rows
			}
		}
		return rows
	}
	if rows := rowsRead(s.enabledPersonalChannels, 0); rows != 0 {
		t.Errorf("read %d channels to find that none is personal", rows)
	}
	if rows := rowsRead(s.virtualChannels, 3); rows != 3 {
		t.Errorf("the first round read %d channels, want 3", rows)
	}
	if rows := rowsRead(s.virtualChannels, 3); rows != 0 {
		t.Errorf("the second round read %d unchanged channels again", rows)
	}
}
