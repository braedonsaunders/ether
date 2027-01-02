package tmdb

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

func TestEroticDiscoverParams(t *testing.T) {
	for _, on := range []bool{false, true} {
		for _, tv := range []bool{false, true} {
			q := DiscoverParams{IncludeSoftcore: on}.values(tv)
			if q.Get("include_adult") != "false" || q.Get("include_softcore") != strconv.FormatBool(on) {
				t.Errorf("unexpected discovery params %v", q)
			}
		}
	}
}

// A title search is also how a file of the owner's is identified: it asks for
// softcore titles with the switch off, and the mark decides what a viewer sees.
func TestEroticSearchAlwaysAsksSoftcore(t *testing.T) {
	asked := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		if q := r.URL.Query(); q.Get("include_softcore") != "true" || q.Get("include_adult") != "false" {
			t.Errorf("%s asked %v", r.URL.Path, q)
		}
		_, _ = io.WriteString(w, `{"page":1,"total_pages":1,"results":[]}`)
	}))
	defer srv.Close()
	c := New("fixture", slog.Default(), WithBaseURL(srv.URL), WithRateLimit(100000, 100000))
	defer c.Close()
	ctx := t.Context()
	for _, search := range []func() error{
		func() error { _, err := c.SearchMoviesByYear(ctx, "quartz", 1, 2001); return err },
		func() error { _, err := c.SearchTVByYear(ctx, "quartz", 1, 2001); return err },
		func() error { _, err := c.SearchMulti(ctx, "quartz", 1); return err },
	} {
		if err := search(); err != nil {
			t.Fatal(err)
		}
	}
	if asked != 3 {
		t.Fatalf("searches %d", asked)
	}
}
