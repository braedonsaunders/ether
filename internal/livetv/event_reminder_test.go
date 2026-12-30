package livetv

import (
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func TestEventReminderFollowsConfirmedStart(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 29, 13, 0, 0, 0, time.UTC)
	s := testService(t, Options{Now: func() time.Time { return now }})
	u := &core.User{ID: 2}
	if _, err := s.o.DB.Exec("INSERT INTO auth_users(id,username,title,active,created_at,updated_at) VALUES(?,'viewer','Viewer',1,0,0)", 2); err != nil {
		t.Fatal(err)
	}
	refresh := func(name string) {
		t.Helper()
		if _, err := s.ImportSource(ctx, Source{ID: "bay", Name: "Bay", Playlist: m3uFixture("a=PPV 01: "+name, "b=Willow")}); err != nil {
			t.Fatal(err)
		}
	}
	const first = "Otters @ Comets | 29 Dec 13:30-15:00"
	const moved = "Otters @ Comets | 29 Dec 13:45-15:00"
	refresh(first)
	cs, err := s.Channels(ctx)
	if err != nil || len(cs) != 2 {
		t.Fatal(err, len(cs))
	}
	schedule := func(on bool) {
		t.Helper()
		policy, err := readTidyPolicy(ctx, s.o.DB)
		if err != nil {
			t.Fatal(err)
		}
		policy.Schedule = nil
		if on {
			policy.Schedule = []tidyGroup{{SourceID: "bay", Group: cs[0].Group}}
		}
		if _, err := s.tidyChannels(ctx, tidyDraft{tidyPolicy: policy}, true); err != nil {
			t.Fatal(err)
		}
	}
	schedule(true)
	guideID := func() string {
		t.Helper()
		ps, err := s.Guide(ctx, u, now, now.Add(time.Hour))
		if err != nil || len(ps) != 2 {
			t.Fatal(err, ps)
		}
		var id string
		for _, p := range ps {
			if strings.Contains(p.Item.Title, "Otters") {
				id = p.ID
				continue
			}
			if _, err := s.newReminder(ctx, u, p.ID); err == nil {
				t.Fatal("ordinary gap accepted")
			}
		}
		if id == "" {
			t.Fatal("no event")
		}
		if _, err := s.dvrFindProgramme(ctx, u, id); err == nil {
			t.Fatal("label accepted as recording")
		}
		return id
	}
	mark := func() frontend.ReminderResult {
		t.Helper()
		out, err := s.Reminders(ctx, u, frontend.ReminderRequest{Action: "put", ProgrammeID: guideID(), Mode: "switch", Device: "tv"})
		if err != nil || out.Mark.ID == "" {
			t.Fatal(err, out)
		}
		return out
	}
	remove := func(id string) {
		t.Helper()
		if _, err := s.Reminders(ctx, u, frontend.ReminderRequest{Action: "delete", ProgrammeID: id}); err != nil {
			t.Fatal(err)
		}
		state, err := readReminders(ctx, s.o.DB, u.ID)
		if err != nil || len(state.marks) != 0 {
			t.Errorf("cancel left %d reminders: %v", len(state.marks), err)
		}
	}
	check := func(out frontend.ReminderResult, uncertain bool) {
		t.Helper()
		state, err := readReminders(ctx, s.o.DB, u.ID)
		m := state.marks[out.Mark.ID]
		if err != nil || len(state.marks) != 1 || m.Uncertain != uncertain || m.Occurrence == "" || m.ProgrammeID != out.Mark.ProgrammeID || !m.Start.Equal(now.Add(45*time.Minute)) || m.Revision <= out.Revision {
			t.Errorf("after move: %d marks, %v, %v", len(state.marks), err, m)
		}
	}
	old := mark()
	refresh(moved)
	check(old, false)
	remove(old.Mark.ProgrammeID)
	refresh(first)
	old = mark()
	schedule(false)
	refresh(moved)
	schedule(true)
	again := mark()
	if again.Mark.ID != old.Mark.ID {
		t.Errorf("second mark %s replaced %s", again.Mark.ID, old.Mark.ID)
	}
	refresh(moved)
	check(old, false)
	refresh("Stars @ Oaks | 29 Dec 13:55")
	check(old, true)
	remove(again.Mark.ProgrammeID)
}
