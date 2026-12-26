package mediaservers

import (
	"net/http"
	"testing"
	"time"
)

// Until a start has settled, only the server that was never read, or that somebody asks for
// again, is read. What is merely due waits.
func TestAfterAStartOnlyNewServersAreRead(t *testing.T) {
	asked := 0
	s := testService(t, func(*http.Request) (int, string) {
		asked++
		return 200, `{"Items":[],"TotalRecordCount":0}`
	})
	v, err := s.Save(t.Context(), 0, Settings{Protocol: "jellyfin", URL: "https://test.invalid", Token: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	reads := func(what string, dueBefore int64, want bool) {
		t.Helper()
		asked = 0
		if err := s.runDue(t.Context(), dueBefore); err != nil {
			t.Fatal(err)
		}
		if (asked > 0) != want {
			t.Errorf("%s: the server is read %t", what, asked > 0)
		}
	}
	reads("one that is new", 0, true)
	if _, err := s.db.ExecContext(t.Context(), "UPDATE media_servers SET next_run=1"); err != nil {
		t.Fatal(err)
	}
	reads("one that is due", 0, false)
	if _, err := s.Refresh(t.Context(), v.ID); err != nil {
		t.Fatal(err)
	}
	reads("one that somebody asks for", 0, true)
	if _, err := s.db.ExecContext(t.Context(), "UPDATE media_servers SET next_run=1"); err != nil {
		t.Fatal(err)
	}
	reads("one that is due, once the start has settled", time.Now().Unix(), true)
}
