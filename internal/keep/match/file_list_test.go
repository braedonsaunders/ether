package match

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/keep"
)

// The add, its file selection and the binding choose from one checked list
// of the item's files (debrid.KeepChoose): what the binding refuses is
// never selected, at the add or at a resumed selection, and what is
// selected binds. An add whose item has a list Keep refuses is closed and
// the next release has its turn.
func TestOneFileList(t *testing.T) {
	const other = "Signal.S01E03.mkv"
	many := []string{member}
	for i := range 4096 {
		many = append(many, fmt.Sprintf("extra/%d.txt", i))
	}
	for _, tc := range []struct {
		name  string
		files []string
		binds bool
	}{
		{"a pack", []string{member, other}, true},
		{"a leading slash and backslashes", []string{`/Signal\\` + member, `Signal/` + other}, true},
		{"the chosen path twice", []string{member, member}, false},
		{"the chosen path twice, written differently", []string{"Signal/" + member, `Signal\\` + member}, false},
		{"another path twice", []string{member, other, other}, false},
		{"a sidecar twice", []string{member, "readme.txt", "/readme.txt"}, false},
		{"a path that reads as a link", []string{member, "https://host/" + other}, false},
		{"an empty path", []string{member, "/"}, false},
		{"a path too long", []string{member, strings.Repeat("a", 1025)}, false},
		{"too many files", many, false},
	} {
		for _, at := range []string{"the add", "a resumed selection"} {
			t.Run(tc.name+", "+at, func(t *testing.T) {
				account := &ownAccount{answer: "normal"}
				o := newOwnRun(t, account, 2)
				account.files[rankedHash(0)] = tc.files
				o.step(t, at != "the add")
				if at != "the add" {
					// The selection is lost with the process: the item waits again.
					account.statuses[0], account.selects = "waiting_files_selection", nil
				}
				o.drive(t, 24*time.Hour)
				b := must(o.s.Store.Bindings(t.Context(), o.j.KeepID))
				if len(b) != 1 || b[0].HoldID == 0 {
					t.Fatalf("nothing bound: job %+v, open %+v", o.j, o.open(t))
				}
				bound := must(o.s.Store.AllRoutes(t.Context(), b[0].HoldID))[0].ItemID
				if want := map[bool]string{true: "77", false: "78"}[tc.binds]; bound != want || slices.Contains(account.selects, "77") != tc.binds || !tc.binds && !keep.Spent(o.j.Attempts, "r000", rankedHash(0)) {
					t.Fatalf("bound %s, selected %v, job %+v", bound, account.selects, o.j)
				}
			})
		}
	}
}
