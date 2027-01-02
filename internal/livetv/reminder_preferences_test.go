package livetv

import (
	"github.com/braedonsaunders/ether/internal/store"
	"testing"
)

func TestReminderPreferences(t *testing.T) {
	db := store.OpenTest(t)
	ctx := t.Context()
	if _, err := db.Exec("INSERT INTO auth_users(id,username,title,active,created_at,updated_at) VALUES(?,'viewer','Viewer',1,0,0)", 7); err != nil {
		t.Fatal(err)
	}
	s, err := readReminders(ctx, db, 7)
	if err != nil || s.preferences.LeadMinutes != 5 || s.preferences.Mode != "ask" {
		t.Fatal(s, err)
	}
	if err = s.commit(ctx, db, 7, nil, reminderMark{ID: "x", Mode: "ask"}); err != nil {
		t.Fatal(err)
	}
	if err = s.patch(ctx, db, 7, 0, "switch"); err != nil {
		t.Fatal(err)
	}
	if s.marks["x"].Revision != 1 {
		t.Fatal("default mode changed existing mark")
	}
	if err = s.patch(ctx, db, 7, 10, ""); err != nil {
		t.Fatal(err)
	}
	s, err = readReminders(ctx, db, 7)
	if err != nil || s.revision != 3 || s.preferences.Mode != "switch" || s.preferences.LeadMinutes != 10 || s.marks["x"].Mode != "ask" || s.marks["x"].Revision != 3 {
		t.Fatal(s, err)
	}
}
