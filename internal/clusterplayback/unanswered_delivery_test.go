package clusterplayback

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/nodewire"
	"github.com/braedonsaunders/ether/internal/placement"
)

// A player ends the film at a 401, 403, 404 or 409 and asks again after a 503.
// What a server can't check, or one server refuses another, is never the former.
func TestServersThatCannotCheckRefuseNoApp(t *testing.T) {
	get := func(path string) *http.Request { return httptest.NewRequest(http.MethodGet, path, nil) }
	answer := func(name string, want int, serve func(http.ResponseWriter)) {
		t.Helper()
		w := httptest.NewRecorder()
		serve(w)
		if w.Code != want || (want == http.StatusServiceUnavailable) != (w.Header().Get("Retry-After") != "") {
			t.Errorf("%s: %d %v, want %d", name, w.Code, w.Header(), want)
		}
	}
	gate := &Runtime{o: Options{Guard: &nodewire.Guard{}}}
	answer("a server not let in", 503, func(w http.ResponseWriter) { gate.deliveryHTTP(w, get(DeliveryPath)) })
	answer("a server not let in, Plex", 503, func(w http.ResponseWriter) { gate.adapterDeliveryHTTP(w, get(PlexDeliveryPath)) })
	answer("no such route", 404, func(w http.ResponseWriter) { noRoute(w, get("/x"), sql.ErrNoRows) })
	answer("route not read", 503, func(w http.ResponseWriter) { noRoute(w, get("/x"), sql.ErrConnDone) })

	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	cut := &Runtime{o: Options{DB: db}}
	route := Route{Fence: placement.Fence{Session: "s"}}
	answer("authority not read", 503, func(w http.ResponseWriter) {
		cut.fencedDelivery(w, get("/x"), route).WriteHeader(http.StatusOK)
	})
	answer("moved authority not read", 503, func(w http.ResponseWriter) {
		cut.fencedPublicDelivery(w, get("/x"), route).WriteHeader(http.StatusOK)
	})
}
