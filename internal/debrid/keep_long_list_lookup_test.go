package debrid

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

// Above 1000 rows AllDebrid's list shows what is there, and a missing item is
// asked for by its id, after a walk that read the whole list and nothing less:
// only AllDebrid's own answer that it has no such magnet says that it is gone.
func TestKeepLongListLookup(t *testing.T) {
	const id = "5000"
	const gone = `{"status":"error","error":{"code":"MAGNET_INVALID_ID","message":"This magnet ID does not exist or is invalid"}}`
	row := func(id int) string { return fmt.Sprintf(`{"id":%d,"hash":"%040x","statusCode":4}`, id, id) }
	rows := func(n int, more ...string) string {
		out := make([]string, 0, n+len(more))
		for i := 1; i <= n; i++ {
			out = append(out, row(i))
		}
		return `{"status":"success","data":{"magnets":[` + strings.Join(append(out, more...), ",") + `]}}`
	}
	for _, tc := range []struct {
		name   string
		status int
		list   string
		asks   bool // a missing item is asked for by its id
		answer string
		want   KeepAnswer
	}{
		{"1000 rows", 200, rows(1000), false, "", 0},
		{"1001 rows, no such magnet", 200, rows(1001), true, gone, KeepGone},
		{"1001 rows, still there", 200, rows(1001), true, `{"status":"success","data":{"magnets":` + row(5000) + `}}`, KeepPresent},
		{"1001 rows, another error", 200, rows(1001), true, `{"status":"error","error":{"code":"MAGNET_UNKNOWN","message":"Something else"}}`, KeepUnknown},
		{"1001 rows, a cut answer", 200, rows(1001), true, gone[:len(gone)-1], KeepUnknown},
		{"1001 rows, another id", 200, rows(1001), true, `{"status":"success","data":{"magnets":` + row(5001) + `}}`, KeepUnknown},
		{"1001 rows, no row", 200, rows(1001), true, `{"status":"success","data":{"magnets":[]}}`, KeepUnknown},
		{"a row without an id", 200, rows(1001, `{"hash":"`+strings.Repeat("a", 40)+`","statusCode":4}`), false, "", 0},
		{"a row without a hash", 200, rows(1001, `{"id":6000,"statusCode":4}`), false, "", 0},
		{"an id twice", 200, rows(1001, row(1)), false, "", 0},
		{"a row that is no magnet", 200, rows(1001, `7`), false, "", 0},
		{"a part of the list", 206, rows(1001), false, "", 0},
		{"a cut list", 200, rows(1001)[:40000], false, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := obsService(t, []string{config.DebridAllDebrid}, func(_ string, r *http.Request) (int, string) {
				if asked := r.URL.Query().Get("id"); asked == id {
					return 200, tc.answer
				} else if asked != "" {
					t.Errorf("asked for id %s", asked)
				}
				return tc.status, tc.list
			})
			o := s.ObserveKeepAccount(keepReadContext(t.Context()), "id-"+config.DebridAllDebrid, obsClock)
			lookup := o.MissingLookup()
			if (lookup != nil) != tc.asks {
				t.Fatalf("asks by id: %t, coverage %v, %v", lookup != nil, o.Coverage, o.Err)
			}
			if !tc.asks {
				return
			}
			if o.CanProveAbsence() || !o.CanShowPresence() {
				t.Errorf("may prove absence: %t, may show presence: %t", o.CanProveAbsence(), o.CanShowPresence())
			}
			if got := lookup(t.Context(), id); got.Answer != tc.want {
				t.Errorf("%+v, want %v", got, tc.want)
			}
		})
	}
}
