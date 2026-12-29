package watchlist

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/mdblist"
	"github.com/braedonsaunders/ether/internal/store"
)

type passingWatchTransport struct{ body string }

func (p *passingWatchTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{Request: r, StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(p.body))}, nil
}

type passingCatalog struct{ fakeCatalog }

func (c passingCatalog) StoredTitle(ctx context.Context, k core.RatingKey) (*core.Title, error) {
	return c.Get(ctx, k)
}

func TestPassingUnusableMDBListPreservesWatchlist(t *testing.T) {
	ctx := t.Context()
	now := time.Unix(1800000000, 0)
	tr := &passingWatchTransport{}
	movie := core.Title{Key: core.MovieKey(42), Type: core.TypeMovie, Title: "Film", Year: 2025, Released: now.Add(-24 * time.Hour)}
	src := &mdblist.WatchlistSource{Catalog: passingCatalog{fakeCatalog{titles: map[core.RatingKey]core.Title{movie.Key: movie}}}, Client: mdblist.Client{BaseURL: "https://fixture.invalid", HTTP: &http.Client{Transport: tr}}, OwnerKey: func(context.Context, int64) (string, error) { return "fixture", nil }}
	svc := New(store.OpenTest(t), Options{MDBList: src, Now: func() time.Time { return now }})
	if err := svc.SaveSettings(ctx, Settings{Enabled: true, CheckHours: 6}); err != nil {
		t.Fatal(err)
	}
	u := &core.User{ID: 1, IsOwner: true}
	for _, body := range []string{"", "null", "[{}]", `[{"type":"movie"}]`, "[]"} {
		tr.body = `[{"type":"movie","tmdb_id":42,"title":"Film"}]`
		now = now.Add(time.Hour)
		if err := svc.Sync(ctx, u); err != nil {
			t.Fatal(err)
		}
		if got, err := svc.Items(ctx, u); err != nil || len(got) != 1 {
			t.Fatalf("seed %v %v", got, err)
		}
		tr.body = body
		now = now.Add(time.Hour)
		err := svc.Sync(ctx, u)
		got, readErr := svc.Items(ctx, u)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if (len(got) == 0) != (body == "[]") {
			t.Errorf("200 %q: stored %d, error %v", body, len(got), err)
		}
	}
}
