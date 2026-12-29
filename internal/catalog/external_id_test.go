package catalog

import (
	"context"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

type findOnlyTMDB struct {
	TMDB
	err error
}

func (f findOnlyTMDB) FindByExternalID(context.Context, string, string) (*tmdb.FindResult, error) {
	return &tmdb.FindResult{}, f.err
}

type findOnlySource struct {
	layoutSource
	refs []core.ProviderRef
	err  error
}

func (findOnlySource) Capabilities() core.MetadataCaps {
	return core.MetadataCaps{Movies: true, Shows: true}
}

func (f findOnlySource) FindByExternal(context.Context, core.IDs, core.MediaType) ([]core.ProviderRef, error) {
	return f.refs, f.err
}

func TestExternalIDWithoutATitleIsDefiniteOnlyWhenEverySourceAnswered(t *testing.T) {
	down := errors.New("unavailable")
	for _, tc := range []struct {
		name     string
		tmdb     TMDB
		source   core.MetadataSource
		definite bool
	}{
		{"TMDB alone", findOnlyTMDB{}, nil, true},
		{"TMDB down", findOnlyTMDB{err: down}, nil, false},
		{"no TMDB", nil, nil, false},
		{"both answer", findOnlyTMDB{}, findOnlySource{}, true},
		{"the other source has no such title", findOnlyTMDB{}, findOnlySource{err: core.ErrNotFound}, true},
		{"the other source is down", findOnlyTMDB{}, findOnlySource{err: down}, false},
		{"the other source has two", findOnlyTMDB{}, findOnlySource{refs: make([]core.ProviderRef, 2)}, false},
	} {
		c, err := New(store.OpenTest(t), tc.tmdb, config.Catalog{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if tc.source != nil {
			c.MetadataSources().Register(tc.source)
		}
		for _, typ := range []core.MediaType{core.TypeMovie, core.TypeShow, ""} {
			_, err := c.byExternalID(t.Context(), "imdb", "tt7700001", typ, typ != "")
			if err == nil || errors.Is(err, ErrNoSuchTitle) != tc.definite {
				t.Errorf("%s, type %q: %v, want definite %v", tc.name, typ, err, tc.definite)
			}
		}
		c.Close()
	}
}
