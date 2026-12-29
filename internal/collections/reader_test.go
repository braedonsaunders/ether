package collections_test

import (
	"context"
	"errors"
	"strconv"
	"testing"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/core"
)

// Every way to change which titles a collection has, or to delete it, asks whoever
// reads it. A new name does not, and what is refused changes nothing.
func TestReaderIsAsked(t *testing.T) {
	refused := errors.New("refused")
	var answer error
	var asked, deleted []int64
	e := newEnv(t, withOpts(collections.WithReader(
		func(_ context.Context, id int64) error { asked = append(asked, id); return answer },
		func(_ context.Context, id int64) { deleted = append(deleted, id) })))
	a, b := core.MovieKey(101), core.MovieKey(102)
	sp := spec("Picked", "movie", []core.CollectionSource{{Kind: "titles", Keys: []string{a.String()}}})
	made, err := e.svc.CreateSpec(e.ctx, sp)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := strconv.ParseInt(made.ID, 10, 64)
	update := func(change func(*core.CollectionSpec)) func() error {
		return func() error {
			now, err := e.svc.GetSpec(e.ctx, made.ID)
			if err != nil {
				return err
			}
			change(now)
			_, err = e.svc.UpdateSpec(e.ctx, made.ID, *now)
			return err
		}
	}
	for _, tc := range []struct {
		name string
		asks bool
		do   func() error
	}{
		{"a new name", false, update(func(sp *core.CollectionSpec) { sp.Name += "!" })},
		{"another limit", true, update(func(sp *core.CollectionSpec) { sp.Limit++ })},
		{"the top 10", true, update(func(sp *core.CollectionSpec) { sp.Limit, sp.RankedTop10 = 25, true })},
		{"no top 10", true, update(func(sp *core.CollectionSpec) { sp.RankedTop10 = false })},
		{"rotation", true, update(func(sp *core.CollectionSpec) { sp.Rotate = &core.CollectionRotate{Size: 1, Every: "daily"} })},
		{"titles", true, func() error {
			_, err := e.svc.EditMembers(e.ctx, made.ID, []core.RatingKey{b}, nil, nil)
			return err
		}},
		{"deleted with others", true, func() error { return e.svc.BulkAction(e.ctx, []string{made.ID}, "delete")[0] }},
	} {
		if tc.asks {
			answer, asked = refused, nil
			before, err := e.svc.GetSpec(e.ctx, made.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err := tc.do(); !errors.Is(err, refused) {
				t.Errorf("%s, refused: %v", tc.name, err)
			}
			after, err := e.svc.GetSpec(e.ctx, made.ID)
			if err != nil || after.Limit != before.Limit || (after.Rotate == nil) != (before.Rotate == nil) || len(after.Sources[0].Keys) != len(before.Sources[0].Keys) || len(deleted) != 0 {
				t.Errorf("%s was refused and done: %+v, %v", tc.name, after, err)
			}
		}
		answer, asked = nil, nil
		if err := tc.do(); err != nil {
			t.Errorf("%s: %v", tc.name, err)
		}
		if tc.asks != (len(asked) == 1 && asked[0] == id) || !tc.asks && len(asked) != 0 {
			t.Errorf("%s asked for %v", tc.name, asked)
		}
	}
	if len(deleted) != 1 || deleted[0] != id {
		t.Errorf("told of %v", deleted)
	}
}
