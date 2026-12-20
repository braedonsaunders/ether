package store

import (
	"iter"
	"slices"
	"strconv"
	"strings"
)

// Placeholders builds an IN-list. Empty lists use NULL; callers should guard them.
func Placeholders(n int) string {
	if n <= 0 {
		return "NULL"
	}
	return strings.Repeat("?,", n-1) + "?"
}

// Chunks iterates bounded batches without copying the source slice.
func Chunks[T any](items []T, size int) iter.Seq[[]T] { return slices.Chunk(items, size) }

// ForUpdate is the row locking suffix for the selected database.
func ForUpdate(d Dialect) string {
	if d == Postgres {
		return " FOR UPDATE"
	}
	return ""
}

// BoolInt is the portable SQL boolean representation.
func BoolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// IntegerKeyRows binds any number of integer keys as one parameter. Use the
// returned SELECT inside IN or as the input to a keyed join.
func IntegerKeyRows[T ~int64](dialect Dialect, keys []T) (query, arg string) {
	data := make([]byte, 0, len(keys)*12+2)
	data = append(data, '[')
	for i, key := range keys {
		if i > 0 {
			data = append(data, ',')
		}
		data = strconv.AppendInt(data, int64(key), 10)
	}
	data = append(data, ']')
	if dialect == Postgres {
		return "SELECT CAST(value AS BIGINT) FROM json_array_elements_text(CAST(? AS JSON))", string(data)
	}
	return "SELECT value FROM json_each(?)", string(data)
}
