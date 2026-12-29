package debrid

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

// readHeld trusts AllDebrid's list for a delete only up to 1000 rows. A
// reading that can call a copy gone must not trust a longer one either.
func TestKeepObservationAllDebridLongList(t *testing.T) {
	for _, tc := range []struct {
		rows  int
		whole bool
	}{{1000, true}, {1001, false}} {
		t.Run(fmt.Sprint(tc.rows), func(t *testing.T) {
			var rows []string
			for i := 1; i <= tc.rows; i++ {
				rows = append(rows, fmt.Sprintf(`{"id":%d,"hash":"%040x","statusCode":4}`, i, i))
			}
			s, _ := obsService(t, []string{config.DebridAllDebrid}, func(string, *http.Request) (int, string) {
				return 200, `{"status":"success","data":{"magnets":[` + strings.Join(rows, ",") + `]}}`
			})
			o := s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)[0]
			if len(o.Rows) != tc.rows || o.CanProveAbsence() != tc.whole {
				t.Errorf("%d rows, may prove absence: %t, want %t", len(o.Rows), o.CanProveAbsence(), tc.whole)
			}
		})
	}
}
