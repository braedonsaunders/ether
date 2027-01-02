package livetv

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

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

// A series in several blocks, and on several channels, is one list of episodes in
// memory. What is unpacked this way is what the plain way gives.
func TestChannelsShareEqualListsOfTitles(t *testing.T) {
	at := time.Date(2026, 12, 25, 20, 0, 0, 0, time.UTC)
	records := &channelRecords{}
	lineup := map[string]int{}
	channels := filledShowcases(at)
	channels = append(channels, bigChannel("big"))
	channels[4].Blocks = []Block{{Items: []Item{}}, {Items: nil}} // empty and absent stay what they are
	unpacked := map[string]Channel{}
	for i, c := range channels {
		for _, id := range []string{fmt.Sprint("one", i), fmt.Sprint("two", i)} {
			c.ID, c.Name = id, id
			raw, err := json.Marshal(c)
			if err != nil {
				t.Fatal(err)
			}
			got, err := records.unpack(id, raw)
			if err != nil {
				t.Fatal(err)
			}
			var plain Channel
			if err := json.Unmarshal(raw, &plain); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, plain) {
				t.Fatalf("channel %s is unpacked in another way", id)
			}
			unpacked[id], lineup[id] = got, i
		}
	}
	episodes := func(id string) *Item { return &unpacked[id].Blocks[2].Sources[0].Sources[3].Items[0] }
	if episodes("one0") != episodes("two0") || &unpacked["one4"].Items[0] != &unpacked["two4"].Items[0] {
		t.Error("two channels with the same titles hold two lists of them")
	}
	if list := unpacked["one4"].Items; cap(list) != len(list) {
		t.Error("whoever adds a title to a channel would write behind the shared list")
	}
	all := len(records.lists)
	for i := range channels {
		delete(lineup, fmt.Sprint("two", i))
	}
	if records.keep(lineup); len(records.lists) != all {
		t.Errorf("%d of %d lists are left while one channel still has each", len(records.lists), all)
	}
	if records.keep(nil); len(records.lists) != 0 || len(records.byID) != 0 {
		t.Errorf("%d lists and %d channels are left without a channel", len(records.lists), len(records.byID))
	}
	broken := append([]byte(`{"items":[{"title":5}],"x":"`), strings.Repeat("x", sharedRecordBytes)...)
	if _, err := records.unpack("broken", append(broken, `"}`...)); err == nil {
		t.Error("a damaged channel is taken for a good one")
	}
}
