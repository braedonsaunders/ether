package livetv

import (
	"encoding/json"
	"fmt"
	"reflect"
	"runtime"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// filledShowcases are the channels that Ether ships, their rules filled with titles.
func filledShowcases(at time.Time) []Channel {
	var out []Channel
	for _, recipe := range showcaseRecipes() {
		c := recipe.channel("show", recipe.number, "America/Toronto", at.AddDate(0, 0, -40))
		film := int64(0)
		for i := range c.Blocks {
			src := &c.Blocks[i].Sources[0]
			for k := range src.Pool {
				if src.Kind == "movies" {
					film++
					src.Items = append(src.Items, Item{Key: core.MovieKey(film), Title: fmt.Sprint("Film ", film), DurationMS: int64(80+k) * 60000})
					continue
				}
				series := ProgramSource{Kind: "show", ShowKey: core.ShowKey(int64(100*i + k + 1))}
				for e := range 30 {
					series.Items = append(series.Items, Item{Key: core.EpisodeKey(int64(100*i+k+1), 1, e+1), ShowKey: series.ShowKey, Season: 1, Episode: e + 1, Title: fmt.Sprint("Part ", e), DurationMS: int64(22+e%4) * 60000})
				}
				src.Sources = append(src.Sources, series)
			}
		}
		out = append(out, c)
	}
	return out
}

// Whatever window is asked, and whatever was made with the same kept parts before,
// a guide of blocks, lineups and films without repeats is the same.
func TestShowcaseScheduleDoesNotDependOnWhatWasMadeBefore(t *testing.T) {
	at := time.Date(2026, 10, 31, 23, 30, 0, 0, time.UTC)
	for _, c := range filledShowcases(at) {
		before, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		long := Schedule(c, at.Add(-24*time.Hour), at.Add(8*24*time.Hour))
		if len(long) < 200 {
			t.Fatalf("%s: only %d programmes", c.Name, len(long))
		}
		shared := c
		shared.memo = &scheduleMemo{}
		Schedule(shared, at.Add(-48*time.Hour), at)
		for _, days := range []int{0, 3, 7} {
			from := at.Add(time.Duration(days) * 24 * time.Hour)
			until := from.Add(12 * time.Hour)
			want := programmeSlice(long, from, until)
			for name, channel := range map[string]Channel{"alone": c, "after another": shared} {
				got := Schedule(channel, from, until)
				if a, b := fmt.Sprintf("%+v", got), fmt.Sprintf("%+v", want); a != b {
					t.Fatalf("%s, day %d, %s: %d programmes, want the %d of the long guide", c.Name, days, name, len(got), len(want))
				}
			}
			for _, p := range want {
				if p.Item.Key != 0 && p.SourceID == "" {
					t.Fatalf("%s: %s names no source", c.Name, p.Item.Title)
				}
			}
		}
		if after, _ := json.Marshal(c); string(after) != string(before) {
			t.Fatalf("%s: making a schedule changed the channel", c.Name)
		}
	}
}

// A guide is walked from the start of its period without repeats, up to two months,
// and each block of each day puts all its titles in order. That must not copy the
// titles: it made a gigabyte of them for one channel.
func TestAGuideDoesNotCopyItsTitlesForEveryDay(t *testing.T) {
	at := time.Date(2026, 10, 31, 23, 30, 0, 0, time.UTC)
	for _, c := range filledShowcases(at) {
		titles := 0
		for _, b := range c.Blocks {
			for _, src := range b.Sources {
				titles += len(src.Items)
				for _, series := range src.Sources {
					titles += len(series.Items)
				}
			}
		}
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		Schedule(c, at.Add(-24*time.Hour), at.Add(8*24*time.Hour))
		runtime.ReadMemStats(&after)
		list := uint64(titles) * uint64(reflect.TypeFor[Item]().Size())
		if made := after.TotalAlloc - before.TotalAlloc; made > 20*list {
			t.Errorf("%s: made %d MB, %d times its %d titles", c.Name, made>>20, made/list, titles)
		} else {
			t.Logf("%s: made %d MB, %d times its %d titles", c.Name, made>>20, made/list, titles)
		}
	}
}

func TestAZoneIsReadOnce(t *testing.T) {
	if first, second := zoneOf("America/Toronto"), zoneOf("America/Toronto"); first != second {
		t.Error("the zone's file is read for every question")
	}
	if zoneOf("No/Such") != time.UTC || zoneOf("") != time.UTC {
		t.Error("a channel without a known zone is not on UTC")
	}
}
