package collections

import (
	"context"
	"encoding/json"
	"net/url"
	"testing"
	"time"
)

type markedDiscover struct{ t *testing.T }

func (d markedDiscover) GetJSON(_ context.Context, _ string, q url.Values, out any) error {
	if q.Get("include_adult") != "false" || q.Get("include_softcore") != "false" {
		d.t.Errorf("discover flags %v", q)
	}
	return json.Unmarshal([]byte(`{"total_pages":1,"total_results":3,"results":[{"id":91,"title":"OakQuartz","adult":true},{"id":92,"title":"MapleQuartz","softcore":true},{"id":93,"title":"AshQuartz"}]}`), out)
}
func TestEroticCollectionDiscovery(t *testing.T) {
	api := newTMDBAPI(markedDiscover{t}, time.Now)
	rows, n, err := api.discover(t.Context(), "movie", url.Values{"include_adult": {"true"}}, 10, 1)
	if err != nil || len(rows) != 1 || n != 1 || rows[0].IDs.TMDB != 93 {
		t.Fatalf("items %d total %d err %v", len(rows), n, err)
	}
}
