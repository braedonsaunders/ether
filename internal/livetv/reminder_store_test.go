package livetv

import (
	"errors"
	"github.com/braedonsaunders/ether/internal/store"
	"testing"
	"time"
)

func TestReminderStore(t *testing.T) {
	db := store.OpenTest(t)
	ctx := t.Context()
	if _, err := db.Exec("INSERT INTO auth_users(id,username,title,active,created_at,updated_at) VALUES(?,'viewer','Viewer',1,0,0)", 1); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM livetv_reminders").Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}

	read := func(viewer int64) reminderState {
		st, err := readReminders(ctx, db, viewer)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	a, b := read(1), read(1)
	start := time.Unix(400, 0).UTC()
	m := reminderMark{ID: "a", ChannelID: "x", Start: start, End: start.Add(time.Hour)}
	if err := a.commit(ctx, db, 1, nil, m); err != nil {
		t.Fatal(err)
	}
	if err := b.commit(ctx, db, 1, nil, m); err != errReminderConflict {
		t.Fatal(err)
	}
	a, b = read(1), read(1)
	if len(read(2).marks) != 0 || a.marks["a"].Revision != 1 || !a.marks["a"].expires().Equal(start.Add(time.Minute)) {
		t.Fatal(a)
	}
	answers := make(chan error, 2)
	for _, s := range []reminderState{a, b} {
		go func() { answers <- s.commit(ctx, db, 1, []string{"a"}) }()
	}
	first, second := <-answers, <-answers
	if first != nil {
		first, second = second, first
	}
	if first != nil || second != errReminderConflict {
		t.Fatal(first, second)
	}
	if after := read(1); after.revision != 2 || len(after.marks) != 0 {
		t.Fatal(after)
	}
}

func TestReminderRemovedDuringWrite(t *testing.T) {
	db := store.OpenTest(t)
	ctx := t.Context()
	st, err := readReminders(ctx, db, 9)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.commit(ctx, db, 9, nil, reminderMark{ID: "late"}); err == nil {
		t.Fatal("restored deleted viewer")
	}
}

func TestReminderLaterInsertChecksMembership(t *testing.T) {
	db := store.OpenTest(t)
	ctx := t.Context()
	if _, err := db.Exec("INSERT INTO auth_users(id,username,title,active,created_at,updated_at) VALUES(7,'viewer','Viewer',1,0,0)"); err != nil {
		t.Fatal(err)
	}
	s, err := readReminders(ctx, db, 7)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.commit(ctx, db, 7, nil); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("UPDATE auth_users SET active=0 WHERE id=7"); err != nil {
		t.Fatal(err)
	}
	if err = s.commit(ctx, db, 7, nil, reminderMark{ID: "new"}); err == nil {
		t.Fatal("inactive viewer created another mark")
	}
}

// While the writer holds the revised preference and is about to insert,
// a removal on a second connection must stop before taking its DELETE snapshot.
func TestReminderPostgresPurgeBarrier(t *testing.T) {
	db := store.OpenTest(t)
	if store.DialectOf(db) != store.Postgres {
		t.Skip("requires PostgreSQL row locks")
	}
	ctx := t.Context()
	if _, err := db.Exec("INSERT INTO auth_users(id,username,title,active,created_at,updated_at) VALUES(7,'viewer','Viewer',1,0,0)"); err != nil {
		t.Fatal(err)
	}
	s, err := readReminders(ctx, db, 7)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.commit(ctx, db, 7, nil); err != nil {
		t.Fatal(err)
	}
	removal, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer removal.Rollback()
	checked := false
	check := func() time.Time {
		checked = true
		var code interface{ SQLState() string }
		if _, err := removal.ExecContext(ctx, "SELECT id FROM auth_membership_epoch WHERE id=1 FOR UPDATE NOWAIT"); !errors.As(err, &code) || code.SQLState() != "55P03" {
			t.Fatalf("purge could pass membership lock: %v", err)
		}
		return guideTestNow
	}
	if err = s.commitBefore(ctx, db, 7, check, guideTestNow.Add(time.Minute), nil, reminderMark{ID: "new"}); err != nil || !checked {
		t.Fatal(err)
	}
}
