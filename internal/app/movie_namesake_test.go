package app

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// Another film counts only if TMDB calls it exactly so, in that year; one of a name with
// more films than are read may be among the rest. Without TMDB the catalogue decides
// alone. Play never gets here.
func TestMovieNamesake(t *testing.T) {
	body, later, asked := "", "", []string{}
	a := &App{tmdb: tmdb.New("fixture", quietLog(), tmdb.WithMaxRetries(0), tmdb.WithCacheTTL(0), tmdb.WithTestTransport(keepTransport(func(r *http.Request) (*http.Response, error) {
		asked = append(asked, r.URL.Path+" "+r.URL.Query().Get("query")+" "+r.URL.Query().Get("primary_release_year"))
		body := body
		if page := r.URL.Query().Get("page"); later != "" && page == "3" {
			body = later
		}
		if body == "" {
			return nil, core.ErrSourceUnavailable
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
	})))}
	defer a.tmdb.Close()
	wanted, keep := core.MovieKey(1), core.WithKeptBackground(t.Context())
	page := func(pages, films string) string {
		return `{"page":1,"total_pages":` + pages + `,"results":[` + films + `]}`
	}
	for _, tc := range []struct {
		name, body    string
		another, fail bool
		pages         int
	}{
		{"another of the name", page("1", `{"id":2,"title":"Beast","release_date":"2022-08-19"}`), true, false, 1},
		{"by its original name", page("1", `{"id":2,"title":"Bestie","original_title":"Beast","release_date":"2022-08-19"}`), true, false, 1},
		{"with an article", page("1", `{"id":2,"title":"The Beast","release_date":"2022-08-19"}`), false, false, 1},
		{"the film itself", page("1", `{"id":1,"title":"Beast","release_date":"2022-08-19"}`), false, false, 1},
		{"another year", page("1", `{"id":2,"title":"Beast","release_date":"2021-08-19"}`), false, false, 1},
		{"a longer name", page("1", `{"id":2,"title":"Beast of War","release_date":"2022-08-19"}`), false, false, 1},
		{"none", page("1", ""), false, false, 1},
		{"more pages than are read", page("4", ""), true, false, 3},
		{"three pages without it", page("3", ""), false, false, 3},
		{"on the third page", "", true, false, 3},
		{"no answer", "", false, true, 1},
	} {
		body, later, asked = tc.body, "", nil
		if tc.name == "on the third page" {
			body, later = page("3", ""), page("3", `{"id":2,"title":"Beast","release_date":"2022-08-19"}`)
		}
		got, err := a.movieNamesake(keep, wanted, "Beast", 2022)
		if got != tc.another || (err != nil) != tc.fail || len(asked) != tc.pages || !strings.HasSuffix(asked[0], "/search/movie Beast 2022") {
			t.Errorf("%s: %t, %v, asked %v", tc.name, got, err, asked)
		}
	}
	asked = nil
	if got, err := a.movieNamesake(core.WithExplicitPlay(t.Context()), wanted, "Beast", 2022); got || err == nil || len(asked) != 0 {
		t.Errorf("a play: %t, %v, asked %v", got, err, asked)
	}
	keyless := &App{tmdb: tmdb.New("", quietLog())}
	defer keyless.tmdb.Close()
	for name, off := range map[string]*App{"no TMDB": {}, "no key": keyless} {
		if got, err := off.movieNamesake(keep, wanted, "Beast", 2022); got || err != nil {
			t.Errorf("%s: %t, %v", name, got, err)
		}
	}
}
