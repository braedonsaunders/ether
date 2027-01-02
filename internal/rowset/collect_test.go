package rowset

import (
	"errors"
	"slices"
	"testing"
)

type cursor struct {
	left   int
	closed bool
	err    error
}

func (c *cursor) Next() bool   { return c.left > 0 }
func (c *cursor) Close() error { c.closed = true; return nil }
func (c *cursor) Err() error   { return c.err }
func (c *cursor) Scan(dest ...any) error {
	*dest[0].(*int) = c.left
	c.left--
	return nil
}

func TestValuesQueryAndIterationErrors(t *testing.T) {
	want := errors.New("query failed")
	if got, err := Values[int](nil, want); got != nil || err != want {
		t.Fatalf("query: %v %v", got, err)
	}
	empty := &cursor{}
	if got, err := Values[int](empty, nil); got != nil || err != nil || !empty.closed {
		t.Fatalf("empty: %v %v closed=%t", got, err, empty.closed)
	}
	rows := &cursor{left: 2, err: want}
	if got, err := Values[int](rows, nil); !slices.Equal(got, []int{2, 1}) || err != want || !rows.closed {
		t.Fatalf("iteration: %v %v closed=%t", got, err, rows.closed)
	}
}

func TestCollectDiscardsRowsOnScanError(t *testing.T) {
	type item struct{ id int }
	rows := &cursor{left: 2}
	want := errors.New("bad second row")
	got, err := Collect(rows, nil, func(v *item) error {
		if v.id != 0 {
			t.Fatal("reused previous value")
		}
		if rows.left == 1 {
			return want
		}
		return rows.Scan(&v.id)
	})
	if got != nil || err != want || !rows.closed {
		t.Fatalf("scan: %v %v closed=%t", got, err, rows.closed)
	}
}
