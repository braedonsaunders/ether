package searchfile

import (
	"cmp"
	"math"
	"math/bits"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"unicode/utf8"
)

// Snapshot is the part of the index that is in memory: each title's key and
// what ranks it, by ordinal in key order, and the words of all names. It never
// changes; a batch publishes a new one. A search holds one from its first
// question to its last, so that its pages and its total agree.
type Snapshot struct {
	keys   []int64
	kind   []Kind
	year   []uint16
	rank   []uint16
	series []int64
	rating []uint8
	known  []uint16 // popularity alone, on a scale of its own (popular)
	words  *vocabulary
	names  uint64 // another number for other names or ordinals

	applied int64 // every change before this position is in it
	part    bool  // the file is still being filled
}

// namesNumber counts the states of names that this process has seen, of every
// file: what is kept for one never fits another.
var namesNumber atomic.Uint64

func emptySnapshot() *Snapshot {
	var b vocabularyBuilder
	return &Snapshot{words: b.done(), names: namesNumber.Add(1)}
}

// Len is the number of titles.
func (s *Snapshot) Len() int { return len(s.keys) }

func (s *Snapshot) Key(ord uint32) int64    { return s.keys[ord] }
func (s *Snapshot) Kind(ord uint32) Kind    { return s.kind[ord] &^ held }
func (s *Snapshot) Year(ord uint32) int     { return int(s.year[ord]) }
func (s *Snapshot) Rank(ord uint32) int     { return int(s.rank[ord]) }
func (s *Snapshot) Series(ord uint32) int64 { return s.series[ord] }
func (s *Snapshot) Rating(ord uint32) int   { return int(s.rating[ord]) }

// Library reports a title of the browsable catalogue (Title.Library).
func (s *Snapshot) Library(ord uint32) bool { return s.kind[ord]&held != 0 }

// Popularity puts titles in the order of their popularity: more for a higher one. A
// step is a twentieth of a percent.
func (s *Snapshot) Popularity(ord uint32) int { return int(s.known[ord]) }

// PopularityOf is Snapshot.Popularity of a title that is not in the file.
func PopularityOf(popularity float64) int { return int(popular(popularity)) }

// popular is a popularity as five bits of exponent and eleven of fraction.
func popular(p float64) uint16 {
	const lowest = (127 - 14) << 11
	return uint16(min(max(int64(math.Float32bits(float32(max(p, 0)))>>12)-lowest, 0), math.MaxUint16))
}

// Applied is the position in the database's journal before which every change is in
// the snapshot.
func (s *Snapshot) Applied() int64 { return s.applied }

// Part reports that more titles are coming, and all people: the file was being filled
// when this was taken.
func (s *Snapshot) Part() bool { return s.part }

func (s *Snapshot) at(applied int64) *Snapshot {
	out := *s
	out.applied = applied
	return &out
}

// Find returns the ordinal of key.
func (s *Snapshot) Find(key int64) (uint32, bool) {
	at, ok := slices.BinarySearch(s.keys, key)
	return uint32(at), ok
}

// Bytes is about how much memory the snapshot takes.
func (s *Snapshot) Bytes() int {
	return len(s.keys)*(8+1+2+2+8+1+2) + len(s.words.text) + len(s.words.masks)*(4+1+4+4)
}

func small(n int) uint16 { return uint16(min(max(n, 0), 1<<16-1)) }
func tiny(n int) uint8   { return uint8(min(max(n, 0), 1<<8-1)) }

// changed is one column of s after the changes, or the column itself.
func changed[T comparable](s *Snapshot, column []T, changes []Title, value func(Title) T) []T {
	own := false
	for _, t := range changes {
		ord, ok := s.Find(t.Key)
		if !ok || column[ord] == value(t) {
			continue
		}
		if !own {
			column, own = slices.Clone(column), true
		}
		column[ord] = value(t)
	}
	return column
}

// with returns s after the changes, which are in key order. A Title with Kind 0
// is gone.
func (s *Snapshot) with(changes []Title, words *vocabulary, namesMoved bool) *Snapshot {
	out := &Snapshot{words: words, names: s.names}
	moved := false
	for _, t := range changes {
		_, had := s.Find(t.Key)
		moved = moved || had != (t.Kind != 0)
	}
	if namesMoved || moved {
		out.names = namesNumber.Add(1)
	}
	if !moved {
		// Mostly the popularities alone move: the rest is shared.
		out.keys = s.keys
		out.kind = changed(s, s.kind, changes, func(t Title) Kind { return t.kept() })
		out.year = changed(s, s.year, changes, func(t Title) uint16 { return small(t.Year) })
		out.rank = changed(s, s.rank, changes, func(t Title) uint16 { return small(t.Rank) })
		out.series = changed(s, s.series, changes, func(t Title) int64 { return t.Series })
		out.rating = changed(s, s.rating, changes, func(t Title) uint8 { return tiny(t.Rating) })
		out.known = changed(s, s.known, changes, func(t Title) uint16 { return popular(t.Popularity) })
		return out
	}
	n := len(s.keys) + len(changes)
	out.keys, out.kind, out.year = make([]int64, 0, n), make([]Kind, 0, n), make([]uint16, 0, n)
	out.rank, out.series, out.rating, out.known = make([]uint16, 0, n), make([]int64, 0, n), make([]uint8, 0, n), make([]uint16, 0, n)
	at := 0
	copyTo := func(end int) {
		out.keys = append(out.keys, s.keys[at:end]...)
		out.kind = append(out.kind, s.kind[at:end]...)
		out.year = append(out.year, s.year[at:end]...)
		out.rank = append(out.rank, s.rank[at:end]...)
		out.series = append(out.series, s.series[at:end]...)
		out.rating = append(out.rating, s.rating[at:end]...)
		out.known = append(out.known, s.known[at:end]...)
		at = end
	}
	for _, t := range changes {
		ord, had := s.Find(t.Key)
		copyTo(int(ord))
		if had {
			at++
		}
		if t.Kind != 0 {
			out.keys = append(out.keys, t.Key)
			out.kind = append(out.kind, t.kept())
			out.year = append(out.year, small(t.Year))
			out.rank = append(out.rank, small(t.Rank))
			out.series = append(out.series, t.Series)
			out.rating = append(out.rating, tiny(t.Rating))
			out.known = append(out.known, popular(t.Popularity))
		}
	}
	copyTo(len(s.keys))
	return out
}

// vocabulary is every word of a name, sorted, with the number of names that
// hold it.
type vocabulary struct {
	text    string   // the words one after the other
	offsets []uint32 // where each begins, and the end
	before  []uint32 // names of all the words before each, and of all
	masks   []uint32 // which letters a word has, folded into 32 bits
	lengths []uint8  // letters
}

func (v *vocabulary) len() int          { return len(v.masks) }
func (v *vocabulary) word(i int) string { return v.text[v.offsets[i]:v.offsets[i+1]] }

func wordMask(word string) (mask uint32) {
	for _, r := range word {
		mask |= 1 << (uint32(r) % 32)
	}
	return mask
}

type vocabularyBuilder struct {
	v    vocabulary
	text strings.Builder
	sum  uint32
}

func (b *vocabularyBuilder) add(word string, names uint32) {
	b.v.offsets = append(b.v.offsets, uint32(b.text.Len()))
	b.v.before = append(b.v.before, b.sum)
	b.v.masks = append(b.v.masks, wordMask(word))
	b.v.lengths = append(b.v.lengths, uint8(min(255, utf8.RuneCountInString(word))))
	b.text.WriteString(word)
	b.sum += names
}

func (b *vocabularyBuilder) done() *vocabulary {
	b.v.offsets = append(b.v.offsets, uint32(b.text.Len()))
	b.v.before = append(b.v.before, b.sum)
	b.v.text = b.text.String()
	return &b.v
}

// with returns v with changed numbers of names; a word that none holds goes.
func (v *vocabulary) with(changes map[string]int) *vocabulary {
	words := make([]string, 0, len(changes))
	for word, n := range changes {
		if n != 0 {
			words = append(words, word)
		}
	}
	if len(words) == 0 {
		return v
	}
	slices.Sort(words)
	var b vocabularyBuilder
	b.text.Grow(len(v.text) + 8*len(words))
	at := 0
	keep := func(end int) {
		for ; at < end; at++ {
			b.add(v.word(at), v.before[at+1]-v.before[at])
		}
	}
	for _, word := range words {
		i, had := v.find(word)
		keep(i)
		n := changes[word]
		if had {
			n += int(v.before[i+1] - v.before[i])
			at++
		}
		if n > 0 {
			b.add(word, uint32(n))
		}
	}
	keep(v.len())
	return b.done()
}

func (v *vocabulary) find(word string) (int, bool) {
	i := sort.Search(v.len(), func(i int) bool { return v.word(i) >= word })
	return i, i < v.len() && v.word(i) == word
}

// Names moves when a name, or the place of a title in memory, has changed; not
// for a popularity.
func (s *Snapshot) Names() uint64 { return s.names }

// NamesWith returns how many names hold word.
func (s *Snapshot) NamesWith(word string) int64 {
	if i, ok := s.words.find(word); ok {
		return int64(s.words.before[i+1] - s.words.before[i])
	}
	return 0
}

// Beginning describes the words that begin with prefix and end before end,
// prefix itself left out: how many there are, how many names they have
// together, and the first.
func (s *Snapshot) Beginning(prefix, end string) (words int, names int64, first string) {
	from, had := s.words.find(prefix)
	if had {
		from++
	}
	to := s.words.len()
	if end != "" {
		to, _ = s.words.find(end)
	}
	if to <= from {
		return 0, 0, ""
	}
	return to - from, int64(s.words.before[to] - s.words.before[from]), s.words.word(from)
}

// Near is a word of the vocabulary that word may have been meant to be.
type Near struct {
	Word  string
	Names int64
	Edits int
}

// Near returns up to limit words that distance puts within edits of word: the
// nearest first, then the more frequent. distance is asked only for words that
// could be that near.
func (s *Snapshot) Near(word string, edits, limit int, distance func(string) (int, bool)) []Near {
	mask, length := wordMask(word), utf8.RuneCountInString(word)
	var out []Near
	for i, m := range s.words.masks {
		n := int(s.words.lengths[i])
		if n < length-edits || n > length+edits || bits.OnesCount32(m&^mask) > edits || bits.OnesCount32(mask&^m) > edits {
			continue
		}
		other := s.words.word(i)
		if other == word {
			continue
		}
		if d, ok := distance(other); ok {
			out = append(out, Near{other, int64(s.words.before[i+1] - s.words.before[i]), d})
		}
	}
	slices.SortFunc(out, func(a, b Near) int {
		return cmp.Or(cmp.Compare(a.Edits, b.Edits), cmp.Compare(b.Names, a.Names), strings.Compare(a.Word, b.Word))
	})
	return out[:min(len(out), limit)]
}

// Words returns every word with the number of names that hold it. It is for
// tests: the list is long.
func (s *Snapshot) Words() map[string]int {
	words := make(map[string]int, s.words.len())
	for i := range s.words.len() {
		words[s.words.word(i)] = int(s.words.before[i+1] - s.words.before[i])
	}
	return words
}
