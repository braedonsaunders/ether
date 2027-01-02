package extras

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// An empty list of a title that isn't known at Plex doesn't hide its trailers
// once it is, and a lookup that failed leaves no list behind.
func TestEmptyListOfUnknownTitleHidesNothing(t *testing.T) {
	const guid = "plex://movie/5d7768265af944001f1f6976"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"ex1","title":"Official Trailer","subtype":"trailer","extraType":1,"Media":[{"container":"mp4","videoCodec":"h264","audioCodec":"aac","height":1080,"url":"https://cdn.example/trailer.mp4"}]}]}}`)
	}))
	defer upstream.Close()
	known, failed := "", errors.New("down")
	s := New(Options{DB: store.OpenTest(t),
		Config:   func() config.Extras { return config.Extras{Enabled: true} },
		LookPath: func(string) (string, error) { return "", errors.New("none") },
		Discover: NewPlexDiscover(PlexDiscoverOptions{BaseURL: upstream.URL, HTTP: upstream.Client(),
			Token:       func() string { return "fixture" },
			CachedGUID:  func(context.Context, core.RatingKey) string { return known },
			ResolveGUID: func(context.Context, core.RatingKey) (string, error) { return known, failed },
		})})
	defer s.Close()
	film := core.Title{Key: core.MovieKey(550), Type: core.TypeMovie, IDs: core.IDs{TMDB: 550}, Title: "Fjord Harbor"}
	if list, err := s.List(t.Context(), &film, "en"); err == nil {
		t.Fatalf("List = %v after a failed lookup, want an error", list)
	}
	failed = nil
	if list, err := s.List(t.Context(), &film, "en"); err != nil || len(list) != 0 {
		t.Fatalf("List = %v, %v for a title Plex doesn't have", list, err)
	}
	known = guid
	if list, err := s.List(t.Context(), &film, "en"); err != nil || len(list) != 1 {
		t.Fatalf("List = %v, %v once Plex has it", list, err)
	}
}

// The list that was asked for while the title's identity was still looked up
// is there for the next opening, which knows it. Plex isn't asked again.
func TestListOfTitleFoundMeanwhileIsKept(t *testing.T) {
	const guid = "plex://movie/5d7768265af944001f1f6976"
	for _, tc := range []struct{ name, rows string }{
		{"trailer", `{"ratingKey":"ex1","title":"Official Trailer","subtype":"trailer","extraType":1,"Media":[{"container":"mp4","videoCodec":"h264","audioCodec":"aac","height":1080,"url":"https://cdn.example/trailer.mp4"}]}`},
		{"none", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var asked atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				asked.Add(1)
				io.WriteString(w, `{"MediaContainer":{"size":`+map[bool]string{true: "0", false: "1"}[tc.rows == ""]+`,"Metadata":[`+tc.rows+`]}}`)
			}))
			defer upstream.Close()
			var known atomic.Value
			known.Store("")
			s := New(Options{DB: store.OpenTest(t),
				Config:   func() config.Extras { return config.Extras{Enabled: true} },
				LookPath: func(string) (string, error) { return "", errors.New("none") },
				Discover: NewPlexDiscover(PlexDiscoverOptions{BaseURL: upstream.URL, HTTP: upstream.Client(),
					Token:       func() string { return "fixture" },
					CachedGUID:  func(context.Context, core.RatingKey) string { return known.Load().(string) },
					ResolveGUID: func(context.Context, core.RatingKey) (string, error) { known.Store(guid); return guid, nil },
				})})
			defer s.Close()
			film := core.Title{Key: core.MovieKey(550), Type: core.TypeMovie, IDs: core.IDs{TMDB: 550}, Title: "Fjord Harbor"}
			for range 2 {
				if list, err := s.List(t.Context(), &film, "en"); err != nil || (len(list) == 0) != (tc.rows == "") {
					t.Fatalf("List = %v, %v", list, err)
				}
			}
			if asked.Load() != 1 {
				t.Errorf("Plex was asked for the list %d times, want once", asked.Load())
			}
		})
	}
}
