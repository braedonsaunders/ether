package livetv

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"reflect"
	"sort"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// The order of a shuffled channel decides what is on now, on every server that
// has one: it has to stay exactly what it was when each comparison hashed both
// titles again.
func TestShuffledOrderStaysWhatItWas(t *testing.T) {
	hash := func(seed int64, item Item) uint64 {
		h := sha256.Sum256([]byte(fmt.Sprintf("%d/%d/%s", seed, item.Key, item.Title)))
		return binary.BigEndian.Uint64(h[:8])
	}
	var items []Item
	for i := range 240 {
		switch {
		case i%3 == 0:
			items = append(items, Item{Key: core.MovieKey(int64(i + 1)), Title: fmt.Sprintf("Film %d, ein längerer Name für Gerät №%d", i, i)})
		case i%50 == 1: // the same title twice: equal numbers keep their places
			items = append(items, items[0])
			items[len(items)-1].SourceID = fmt.Sprint(i)
		default: // episodes of several shows, mixed and backwards
			show := int64(1 + i%7)
			items = append(items, Item{Key: core.EpisodeKey(show, 1+i%2, 200-i), ShowKey: core.ShowKey(show), Season: 1 + i%2, Episode: 200 - i, Title: "Part"})
		}
	}
	untouched := append([]Item(nil), items...)
	units := func() [][]Item {
		var out [][]Item
		index := map[core.RatingKey]int{}
		for _, it := range items {
			if it.ShowKey == 0 {
				out = append(out, []Item{it})
				continue
			}
			if i, ok := index[it.ShowKey]; ok {
				out[i] = append(out[i], it)
				continue
			}
			index[it.ShowKey] = len(out)
			out = append(out, []Item{it})
		}
		for _, unit := range out {
			sort.SliceStable(unit, func(a, b int) bool {
				if unit[a].Season != unit[b].Season {
					return unit[a].Season < unit[b].Season
				}
				if unit[a].Episode != unit[b].Episode {
					return unit[a].Episode < unit[b].Episode
				}
				return unit[a].Key < unit[b].Key
			})
		}
		return out
	}
	valuesOf := func(refs []*Item) []Item {
		out := make([]Item, len(refs))
		for i, ref := range refs {
			out[i] = *ref
		}
		return out
	}
	unitValues := func(units [][]*Item) [][]Item {
		out := make([][]Item, len(units))
		for i, unit := range units {
			out[i] = valuesOf(unit)
		}
		return out
	}
	if got := unitValues(unitsOf(refsOf(items))); !reflect.DeepEqual(got, units()) {
		t.Fatal("the episodes of a series are grouped in another way")
	}
	for _, seed := range []int64{0, 1, -7, 71, 1 << 62} {
		for _, salt := range []int64{0, 1793404800, -86400} {
			want := append([]Item(nil), items...)
			sort.SliceStable(want, func(i, j int) bool { return hash(seed+salt, want[i]) < hash(seed+salt, want[j]) })
			if got := valuesOf(shuffleItems(refsOf(items), seed, salt)); !reflect.DeepEqual(got, want) {
				t.Fatalf("seed %d, salt %d: titles in another order", seed, salt)
			}
			wantUnits := units()
			sort.SliceStable(wantUnits, func(i, j int) bool { return hash(seed+salt, wantUnits[i][0]) < hash(seed+salt, wantUnits[j][0]) })
			if got := unitValues(shuffleUnits(unitsOf(refsOf(items)), seed, salt)); !reflect.DeepEqual(got, wantUnits) {
				t.Fatalf("seed %d, salt %d: films and series in another order", seed, salt)
			}
			h := sha256.Sum256([]byte(fmt.Sprintf("r/%d/%d/%d", seed, salt, seed-salt)))
			if got := stepHash(seed, salt, seed-salt); got != binary.BigEndian.Uint64(h[:8]) {
				t.Fatalf("seed %d, salt %d: another random step", seed, salt)
			}
		}
	}
	if !reflect.DeepEqual(items, untouched) {
		t.Fatal("ordering a channel's titles changed the channel")
	}
}

// Each title's number is asked once per order. Asked in every comparison, a week
// of a channel with thousands of titles took most of a second of computing.
func TestAnOrderAsksForEachNumberOnce(t *testing.T) {
	asked := 0
	list := make([]int, 5000)
	for i := range list {
		list[i] = i
	}
	orderBy(list, func(i int) uint64 { asked++; return uint64(i*7919) % 5000 })
	if asked != len(list) {
		t.Fatalf("asked %d times for %d titles", asked, len(list))
	}
}

// A list is ordered anew for every day of a guide, so what it leaves behind
// counts: two copies of the channel's titles at most.
func TestAnOrderDoesNotCopyTheTitlesAgainAndAgain(t *testing.T) {
	var items []Item
	for i := range 2000 {
		items = append(items, Item{Key: core.EpisodeKey(int64(1+i/40), 1, 1+i%40), ShowKey: core.ShowKey(int64(1 + i/40)), Season: 1, Episode: 1 + i%40, Title: "Part"})
	}
	one := int64(len(items)) * int64(reflect.TypeFor[Item]().Size())
	result := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			arrange(refsOf(items), nil, "shuffle", false, 7, 1, 0)
		}
	})
	if got := result.AllocedBytesPerOp(); got > 5*one/2 {
		t.Fatalf("one order left %d bytes behind, more than two copies of %d", got, one)
	}
}
