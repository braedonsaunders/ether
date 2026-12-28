package core

import (
	"strconv"
	"strings"
)

// ShuffleRange is the modulus of the shuffled order: ranks are below it.
//
// A shuffled listing keeps one fixed permutation of its keys in an index.
// Each seed chooses where to start and which direction to walk, so a page is
// two index range reads at any depth.
const ShuffleRange = 2147483647

// ShuffleRankSQL is the permutation as an SQL expression over a key column.
func ShuffleRankSQL(key string) string {
	return "((" + key + "%2147483647)*1103515245+(" + key + "/2147483647)*48271)%2147483647"
}

// ShuffleRank is ShuffleRankSQL for one key.
func ShuffleRank(key int64) int64 {
	return ((key%ShuffleRange)*1103515245 + (key/ShuffleRange)*48271) % ShuffleRange
}

// ShuffleStart is the rank a seed starts from, and whether it walks down.
func ShuffleStart(seed int64, desc bool) (int64, bool) {
	mixed := uint64(seed) + 0x9e3779b97f4a7c15
	mixed = (mixed ^ mixed>>30) * 0xbf58476d1ce4e5b9
	mixed = (mixed ^ mixed>>27) * 0x94d049bb133111eb
	mixed ^= mixed >> 31
	return int64(mixed % ShuffleRange), desc != (mixed>>63 != 0)
}

const shuffleSortPrefix = "shuffle:"

// ShuffleSort is the sort of one seeded shuffle of a plugin library.
func ShuffleSort(seed int64) SortOrder {
	return SortOrder(shuffleSortPrefix + strconv.FormatInt(seed, 10))
}

// ShuffleSortSeed reads the seed of a ShuffleSort.
func ShuffleSortSeed(sort string) (int64, bool) {
	raw, ok := strings.CutPrefix(sort, shuffleSortPrefix)
	if !ok {
		return 0, false
	}
	seed, err := strconv.ParseInt(raw, 10, 64)
	return seed, err == nil
}
