package debrid

import (
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

// Real-Debrid can hold one torrent twice with different files selected. A
// copy with one episode does not make up for the copy with all three.
func TestCleanupCopyWithFewerFiles(t *testing.T) {
	db := store.OpenTest(t)
	for i, spare := range []bool{true, false} {
		t.Run(map[bool]string{true: "RemoveDuplicate", false: "RemoveConfirmed"}[spare], func(t *testing.T) {
			r := newCleanupRig(t, db, config.DebridRealDebrid, 9900+10*i)
			r.files = `"files":[{"id":1,"path":"/a.mkv","bytes":5,"selected":1},{"id":2,"path":"/b.mkv","bytes":5,"selected":1},{"id":3,"path":"/c.mkv","bytes":5,"selected":1}],"links":["https://p.invalid/1","https://p.invalid/2","https://p.invalid/3"]`
			// Older, with only the first file selected (the rig's usual copy).
			one := &cleanupCopy{id: fmt.Sprint(9900 + 10*i + 1001), state: r.state, added: r.added.Add(-time.Hour)}
			r.copies = []*cleanupCopy{one}
			p, _, _, err := r.PreviewCleanup(t.Context(), "account", r.sources())
			if err != nil {
				t.Fatal(err)
			}
			var res CleanupResult
			if spare {
				res, err = p.RemoveDuplicate(t.Context(), 0)
			} else {
				res, err = p.RemoveConfirmed(t.Context(), 0, false)
			}
			if err != nil || res.Outcome == CleanupRemoved || len(r.removed) != 0 {
				t.Errorf("the copy with all three files: %+v %v, removed %v", res, err, r.removed)
			}
		})
	}
}
