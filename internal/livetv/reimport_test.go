package livetv

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// A list that is read again unchanged writes no channel, whatever its lines hold: numbers
// or none, logos, groups, catch-up addresses with a key in them, headers, several lines
// with one guide, and channels that a second list has too.
func TestAnUnchangedListWritesNoChannel(t *testing.T) {
	for _, merges := range []bool{false, true} {
		t.Run(fmt.Sprint("the owner merges channels ", merges), func(t *testing.T) { testUnchangedList(t, merges) })
	}
}

func testUnchangedList(t *testing.T, merges bool) {
	db := store.OpenTest(t)
	s := testService(t, Options{DB: db, Sealer: upgradedSealer(t)})
	event := -1 // where a channel comes in between
	list := func(host string, lines int) string {
		var b strings.Builder
		b.WriteString("#EXTM3U\n")
		for i := range lines {
			if i == event {
				fmt.Fprintf(&b, "#EXTINF:-1 tvg-id=\"event\" group-title=\"Group 1\",The Match\nhttps://%s/live/user/password/event.ts\n", host)
			}
			fmt.Fprintf(&b, `#EXTINF:-1 tvg-id="guide.%d" tvg-name="Channel %d" tvg-logo="https://logos.invalid/%d.png" group-title="Group %d"`, i/2, i, i, i%4)
			switch i % 5 {
			case 0:
				fmt.Fprintf(&b, ` tvg-chno="%d"`, 100+i)
			case 1:
				fmt.Fprintf(&b, ` catchup="default" catchup-days="3" catchup-source="https://%s/archive/%d?start={utc}&token=secret"`, host, i)
			case 2:
				b.WriteString(` tvg-chno="7"`)
			}
			fmt.Fprintf(&b, ",Channel %d\n", i)
			if i%7 == 0 {
				b.WriteString("#EXTVLCOPT:http-user-agent=Player/1.0\n#EXTVLCOPT:http-referrer=https://portal.invalid/\n")
			}
			fmt.Fprintf(&b, "https://%s/live/user/password/%d.ts\n", host, i)
		}
		return b.String()
	}
	_, guide := bigGuide(time.Now().UTC().Truncate(time.Hour), 20, 10, func(int, int) string { return "TV-G" })
	sources := []Source{{ID: "first", Name: "First", Playlist: list("one.invalid", 60), Guide: guide}, {ID: "second", Name: "Second", Playlist: list("two.invalid", 40), Guide: guide}}
	read := func() map[string]string {
		t.Helper()
		out := map[string]string{}
		for _, query := range []string{`SELECT 'channel '||id,data FROM livetv_channels`, `SELECT 'number '||source_id||' '||channel_id,number||' '||group_name||' '||number_origin||' '||playlist_identity FROM livetv_numbers`} {
			rows, err := db.QueryContext(t.Context(), query)
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				var id, data string
				if err := rows.Scan(&id, &data); err != nil {
					t.Fatal(err)
				}
				out[id] = data
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			rows.Close()
		}
		return out
	}
	for range 3 { // the second list's channels become spare inputs of the first's
		for _, src := range sources {
			if _, err := s.ImportSource(t.Context(), src); err != nil {
				t.Fatal(err)
			}
		}
	}
	if merges { // one channel takes ten others of both lists as inputs, and one is renamed
		var ids []string
		for _, name := range []string{"Channel 3", "Channel 4"} {
			var id string
			if err := db.QueryRowContext(t.Context(), `SELECT id FROM livetv_channels WHERE `+store.JSONText(store.DialectOf(db), "data", "sourceId")+`='first' AND `+store.JSONText(store.DialectOf(db), "data", "name")+`=?`, name).Scan(&id); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		c, err := s.Channel(t.Context(), ids[0])
		if err != nil {
			t.Fatal(err)
		}
		c.InputMerge = &ChannelInputMerge{Match: "all", Rules: []OwnerGroupRule{{Field: "name", Op: "matches", Value: "^Channel 1[0-9]$"}}}
		if _, err := s.SaveChannel(t.Context(), c); err != nil {
			t.Fatal(err)
		}
		if c, err = s.Channel(t.Context(), ids[1]); err != nil {
			t.Fatal(err)
		}
		c.Name, c.Favorite, c.Number = "The owner's own", true, "900"
		if _, err := s.SaveChannel(t.Context(), c); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			for _, src := range sources {
				if _, err := s.ImportSource(t.Context(), src); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	before := read()
	if len(before) != 200 {
		t.Fatalf("%d channels and numbers, want 200", len(before))
	}
	writes := countRowWrites(t, db, "livetv_channels")
	for round := range 3 {
		for _, src := range sources {
			wrote := writes()
			if _, err := s.ImportSource(t.Context(), src); err != nil {
				t.Fatal(err)
			}
			if n := writes() - wrote; n != 0 {
				t.Errorf("round %d: %s wrote %d channels", round, src.ID, n)
			}
		}
		after := read()
		fields := map[string]int{}
		for id, data := range after {
			if data == before[id] {
				continue
			}
			var was, is map[string]json.RawMessage
			_ = json.Unmarshal([]byte(before[id]), &was)
			_ = json.Unmarshal([]byte(data), &is)
			if is == nil {
				fields["the number's row"]++
			}
			for key := range is {
				if string(was[key]) != string(is[key]) {
					fields[key]++
				}
			}
		}
		if len(fields) > 0 {
			t.Errorf("round %d: changed: %v", round, fmt.Sprint(slices.Sorted(maps.Keys(fields)), fields))
		}
		before = after
	}

	// An event comes between the others, and goes again. Nobody else's number moves.
	for _, at := range []int{30, -1} {
		event = at
		changed := sources[0]
		changed.Playlist = list("one.invalid", 60)
		wrote := writes()
		if _, err := s.ImportSource(t.Context(), changed); err != nil {
			t.Fatal(err)
		}
		if n := writes() - wrote; n != 1 {
			t.Errorf("one channel came or went, and %d were written", n)
			after := read()
			for id, data := range after {
				if before[id] != "" && before[id] != data {
					t.Logf("%s\n was %s\n is  %s", id, before[id], data)
					break
				}
			}
		}
	}
}
