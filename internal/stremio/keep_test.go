package stremio

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/newznab"
)

type mappingTransport func(*http.Request) (*http.Response, error)

func (f mappingTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestKeepSpecials(t *testing.T) {
	keep := core.WithKeptBackground(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeKeep))
	play := core.WithExplicitPlay(t.Context())

	var loads int
	mapper := NewSpecialMapper(&http.Client{Transport: mappingTransport(func(r *http.Request) (*http.Response, error) {
		loads++
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"meta":{"videos":[{"season":0,"episode":9,"name":"Bonus"}]}}`))}, nil
	})}, "https://map.invalid")
	req := core.SearchRequest{Type: core.TypeEpisode, Episode: 5, EpisodeTitle: "Bonus", IDs: core.IDs{IMDB: "tt123", TMDB: 123}}
	m := Manifest{Resources: Resources{{Name: ResourceStream, Types: []string{TypeSeries}, IDPrefixes: []string{"tt", "tmdb"}}}}
	lookup := func(ctx context.Context, want string, gap bool) {
		ctx, cov := core.WithSearchCoverage(ctx)
		v, ok := LookupStreams(ctx, m, req, nil, mapper)
		if !ok || v.ID != want || cov.Incomplete() != gap {
			t.Errorf("mapping %q gap %v, want %q gap %v", v.ID, cov.Incomplete(), want, gap)
		}
	}

	lookup(keep, "tmdb:123:0:5", true)
	if loads != 0 {
		t.Error("Keep started mapping")
	}
	lookup(play, "tt123:0:9", false)
	lookup(keep, "tt123:0:9", false)
	if loads != 1 {
		t.Error("mapping cache not reused")
	}
}

// A search with few requests asks an add-on once, whatever else it could be
// asked for, and that is a whole answer.
func TestKeepFewRequests(t *testing.T) {
	var asked []string
	client := &http.Client{Transport: mappingTransport(func(r *http.Request) (*http.Response, error) {
		body := `{"streams":[]}`
		if strings.HasSuffix(r.URL.Path, "/manifest.json") {
			body = `{"id":"a","version":"1","name":"a","resources":["stream"],"types":["series"],"idPrefixes":["tt"]}`
		} else {
			asked = append(asked, r.URL.Path)
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Request: r, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	svc := NewService(client)
	c := newznab.New(config.Indexer{ID: "a", Name: "a", Kind: config.IndexerKindStremio, URL: "https://addon.invalid/manifest.json", Enabled: true, UnlimitedDailyLimit: true}, nil, newznab.Options{Backend: svc.Backend})
	keep := core.WithKeptBackground(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeKeep))
	req := core.SearchRequest{Type: core.TypeEpisode, IDs: core.IDs{IMDB: "tt123"}, Title: "Signal", Season: 2}
	aliased := req
	aliased.Episode, aliased.ReleaseAliases = 3, []core.EpisodeNumber{{Season: 1, Episode: 15}}
	for name, q := range map[string]core.SearchRequest{"season": req, "with another number": aliased} {
		asked = nil
		ctx, coverage := core.WithSearchCoverage(core.WithFewRequests(keep))
		ctx, answers := core.WithSourceAnswers(ctx)
		if _, err := c.Search(ctx, q); err != nil || len(asked) != 1 || coverage.Incomplete() || !answers.Answered() {
			t.Errorf("%s: asked %q, %v, incomplete %v, answered %v", name, asked, err, coverage.Incomplete(), answers.Answered())
		}
	}
	asked = nil
	if _, err := c.Search(keep, aliased); err != nil || len(asked) != 2 {
		t.Errorf("a full search asked %q, %v", asked, err)
	}
}
