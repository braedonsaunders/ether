package collections

import (
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

type passingListTransport struct{ body string }

func (p *passingListTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{Request: r, StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(p.body))}, nil
}
func TestPassingUnusableTraktListPreservesCollection(t *testing.T) {
	f := &longListFixture{t: t, lists: &longLists{}, now: time.Unix(1800000000, 0)}
	clock := func() time.Time { return f.now }
	const good = `[{"type":"movie","movie":{"title":"Film 1","ids":{"tmdb":700001}}}]`
	tr := &passingListTransport{good}
	client := tmdb.New("test-key", slog.Default(), tmdb.WithTestTransport(tr), tmdb.WithMaxRetries(0))
	t.Cleanup(client.Close)
	db := store.OpenTest(t)
	cat, err := catalog.New(db, client, config.Catalog{Language: "en-US", Region: "US"}, nil, catalog.WithNow(clock))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cat.Close)
	f.cat = cat
	f.svc, err = New(db, cat, nil, WithNow(clock), WithTMDB(client), WithExternalBases(ExternalBases{TraktAPI: "https://fixture.invalid"}), WithTraktConfig(func() config.Trakt { return config.Trakt{ClientID: "test"} }))
	if err != nil {
		t.Fatal(err)
	}
	f.svc.web.http = &http.Client{Transport: tr}
	f.know(1, 1)
	id := f.create(longListSources["Trakt"])
	for _, body := range []string{"", "null", "[{}]", `[{"type":"movie","movie":{}}]`, "[]"} {
		tr.body = good
		f.mustRun(id, true)
		f.wantStored(id, []int{1})
		tr.body = body
		err := f.run(t.Context(), id, true)
		got, _ := f.stored(id)
		if (len(got) == 0) != (body == "[]") {
			t.Errorf("200 %q: stored %v, error %v", body, got, err)
		}
	}
}
