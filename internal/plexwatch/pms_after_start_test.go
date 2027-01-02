package plexwatch

import (
	"testing"
	"time"
)

// Until a start has settled, only the Plex server that was never read, or that somebody has
// asked for since, is read. What is merely due waits.
func TestAfterAStartOnlyNewPlexServersAreRead(t *testing.T) {
	h := newPMSHarness(t)
	_, added := h.server("one", 100, pmsReceive)
	last := func() (at int64) {
		t.Helper()
		if err := h.svc.db.QueryRowContext(h.ctx, `SELECT last_import FROM plexwatch_pms_viewer WHERE server_id=?`, added.ID).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	reads := func(what string, began int64, want bool) {
		t.Helper()
		before := last()
		h.svc.runOnce(h.ctx, began)
		if (last() != before) != want {
			t.Errorf("%s: it is read %t", what, last() != before)
		}
	}
	h.clock.Add(10 * time.Minute)
	reads("one that is new", h.clock.Now().UnixNano(), true)
	h.clock.Add(10 * time.Minute)
	began := h.clock.Now().UnixNano()
	reads("one that is due", began, false)
	h.clock.Add(time.Minute)
	if _, err := h.svc.db.ExecContext(h.ctx, `UPDATE plexwatch_pms_viewer SET next_run=?`, h.clock.Now().UnixNano()); err != nil {
		t.Fatal(err)
	}
	reads("one that somebody has asked for since", began, true)
	h.clock.Add(10 * time.Minute)
	reads("one that is due, once the start has settled", 0, true)
}
