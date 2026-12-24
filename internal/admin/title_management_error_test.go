package admin

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

type refusedChange struct{}

func (refusedChange) Error() string  { return "a kept list has this collection" }
func (refusedChange) Conflict() bool { return true }

// A change of a title that is refused says why.
func TestTitleManagementRefusal(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		says   string
	}{
		{refusedChange{}, http.StatusConflict, "a kept list has this collection"},
		{core.ErrNotFound, http.StatusNotFound, "Not Found"},
		{core.ErrNotAvailable, http.StatusServiceUnavailable, "Service Unavailable"},
	} {
		w := httptest.NewRecorder()
		writeTitleManagementError(w, tc.err)
		if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.says) {
			t.Errorf("%v: %d %s", tc.err, w.Code, w.Body)
		}
	}
}
