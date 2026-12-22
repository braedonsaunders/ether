package mediux

import (
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"
)

func TestMediaFeedKeepsDatedValidatorAndRejectsTruncatedDay(t *testing.T) {
	calls := 0
	client := newClient(&http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Path != "/feeds/media-sets/2026-12-21" || r.URL.RawQuery != "" {
			t.Errorf("feed got %s", r.URL)
		}
		if calls > 1 && r.Header.Get("If-None-Match") != `W/"finished"` {
			t.Errorf("feed request validator = %q", r.Header.Get("If-None-Match"))
		}
		switch calls {
		case 1:
			resp := testResponse(http.StatusOK, `{"data":[{"kind":"collectionSet","id":1},{"kind":"showSet","id":2}],"meta":{"date":"2026-12-21","totalItems":2,"truncated":false}}`)
			resp.Header.Set("ETag", `W/"finished"`)
			return resp, nil
		case 2:
			return testResponse(http.StatusNotModified, ""), nil
		default:
			return testResponse(http.StatusOK, `{"data":[],"meta":{"date":"2026-12-21","totalItems":50,"truncated":true}}`), nil
		}
	})}, time.Now)
	day := time.Date(2026, 12, 20, 23, 30, 0, 0, time.FixedZone("UTC-5", -5*3600))
	want := []Ref{{Kind: Collection, ID: 1}, {Kind: Show, ID: 2}}
	for range 2 {
		if refs, err := client.MediaFeed(t.Context(), day); err != nil || !slices.Equal(refs, want) {
			t.Fatalf("feed refs: %v (%v)", refs, err)
		}
	}
	if refs, err := client.MediaFeed(t.Context(), day); !errors.Is(err, ErrFeedIncomplete) || len(refs) != 0 {
		t.Fatalf("truncation reused stale data: %v (%v)", refs, err)
	}
}
