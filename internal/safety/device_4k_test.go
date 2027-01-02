package safety

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestDevice4KIsTheViewersOwnChoice(t *testing.T) {
	ctx := t.Context()
	s, err := New(ctx, store.OpenTest(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetDevice4K(ctx, 7, "phone", true); err != nil {
		t.Fatal(err)
	}
	if !s.Device4KAllowed(7, "", "phone") || s.Device4KAllowed(7, "tablet") || s.Device4KAllowed(8, "phone") {
		t.Fatal("the choice must cover one viewer's one device")
	}

	// A save from the console, or settings copied from another viewer, sends
	// the whole policy. It must not replace the list.
	put := func(body string) {
		t.Helper()
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/7", strings.NewReader(body)))
		if w.Code != http.StatusOK {
			t.Fatalf("PUT: %d %s", w.Code, w.Body)
		}
	}
	put(`{"maxBitrateKbps":9000,"devices4k":["someone-else"]}`)
	if !s.Device4KAllowed(7, "phone") || s.Device4KAllowed(7, "someone-else") || s.Get(7).MaxBitrateKbps != 9000 {
		t.Fatalf("console save changed the viewer's phones: %+v", s.Get(7))
	}

	put(`{"devices4kOff":true}`)
	if s.Device4KAllowed(7, "phone") {
		t.Fatal("the owner's switch must win")
	}
	if err := s.SetDevice4K(ctx, 7, "tablet", true); !errors.Is(err, ErrDevices4KOff) {
		t.Fatalf("allowed while locked: %v", err)
	}
	if err := s.SetDevice4K(ctx, 7, "phone", false); err != nil {
		t.Fatalf("turning it off must always work: %v", err)
	}
	put(`{}`)
	if s.Device4KAllowed(7, "phone") {
		t.Fatal("a phone turned off came back")
	}
}
