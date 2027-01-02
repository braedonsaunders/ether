package fanart

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestOnlyUnauthorizedPausesKey(t *testing.T) {
	for status, want := range map[int]int32{401: 2, 403: 5} {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(status)
		}))
		c := NewClient(WithBaseURL(srv.URL))
		for i := range 5 {
			if _, err := c.fetchJSON(t.Context(), fmt.Sprintf("/movies/%d", 100+i), "bad-key", false); err == nil {
				t.Fatal("expected refusal")
			}
		}
		srv.Close()
		if got := hits.Load(); got != want {
			t.Fatalf("%d: got %d requests, want %d", status, got, want)
		}
	}
}
