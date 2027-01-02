package livetv

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func TestReminderActions(t *testing.T) {
	var now atomic.Int64
	now.Store(guideTestNow.UnixMilli())
	s, u, p := reminderFixture(t, &now)
	ctx := t.Context()
	type Q = frontend.ReminderRequest
	call := func(q Q) frontend.ReminderResult {
		t.Helper()
		out, err := s.Reminders(ctx, u, q)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	list := Q{Action: "list", From: p.Start, Until: p.End}
	put := Q{Action: "put", ProgrammeID: p.ID, Mode: "switch", Device: "tv"}
	m := call(put)
	if m.Mark.ID == "" || m.Mark.Mode != "switch" || len(call(list).ProgrammeIDs) != 1 {
		t.Fatal(m)
	}
	other, err := s.Reminders(ctx, &core.User{ID: 3}, list)
	if err != nil || len(other.ProgrammeIDs) != 0 {
		t.Fatal(other, err)
	}
	answer := Q{Action: "answer", ID: m.Mark.ID, Revision: m.Revision, Answer: "watch"}
	if got := call(answer); got.Code != "reminder_stale" || len(got.Items) != 0 {
		t.Fatal(got)
	}
	now.Store(p.Start.Add(-time.Minute).UnixMilli())
	snapshot := Q{Action: "snapshot", Device: "tv"}
	if got := call(snapshot); len(got.Items) != 1 || got.Items[0].Mode != "switch" {
		t.Fatal(got)
	}
	if got := call(Q{Action: "snapshot", Device: "other"}); len(got.Items) != 1 || got.Items[0].Mode != "ask" {
		t.Fatal(got)
	}
	call(Q{Action: "patch", Mode: "switch"})
	if got := call(answer); got.ChannelID != p.ChannelID || got.Code != "" {
		t.Fatal(got)
	}
	if got := call(answer); got.Code != "reminder_stale" || len(got.Items) > 0 {
		t.Fatal(got)
	}
	call(put)
	if got := call(answer); got.Code != "reminder_stale" || len(got.Items) != 1 {
		t.Fatal(got)
	}
	now.Store(p.Start.UnixMilli())
	if got := call(put); got.Code != "reminder_started" {
		t.Fatal(got)
	}
	now.Store(p.Start.Add(time.Minute).UnixMilli())
	if got := call(list); len(got.ProgrammeIDs) != 0 {
		t.Fatal(got)
	}
}

func TestReminderGuardedAnswer(t *testing.T) {
	var now atomic.Int64
	now.Store(guideTestNow.UnixMilli())
	s, u, p := reminderFixture(t, &now)
	ctx := t.Context()
	db := s.o.DB
	m, err := s.newReminder(ctx, u, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	state, err := readReminders(ctx, db, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	m.Uncertain, m.Mode, m.Device = true, "switch", "tv"
	if err := state.commit(ctx, db, u.ID, nil, m); err != nil {
		t.Fatal(err)
	}
	now.Store(p.Start.Add(-time.Minute).UnixMilli())
	q := frontend.ReminderRequest{Action: "snapshot", Device: "tv"}
	out, err := s.Reminders(ctx, u, q)
	if err != nil || len(out.Items) != 1 || !out.Items[0].Uncertain || out.Items[0].Mode != "ask" || out.Items[0].Title != "" {
		t.Fatal(out, err)
	}
	q.Action, q.Answer, q.ID, q.Revision = "answer", "watch", m.ID, out.Items[0].Revision
	if err := s.SavePolicy(ctx, Policy{UserID: u.ID, Disabled: true}); err != nil {
		t.Fatal(err)
	}
	if out, err := s.Reminders(ctx, u, q); err != nil || out.Code != "reminder_stale" || len(out.Items) != 0 || out.ChannelID != "" {
		t.Fatal(out, err)
	}
	if err := s.SavePolicy(ctx, Policy{UserID: u.ID}); err != nil {
		t.Fatal(err)
	}
	type response struct {
		out frontend.ReminderResult
		err error
	}
	results := make(chan response, 2)
	for _, answer := range []string{"watch", "dismiss"} {
		go func(req frontend.ReminderRequest) {
			req.Answer = answer
			out, err := s.Reminders(ctx, u, req)
			results <- response{out, err}
		}(q)
	}
	a, b := <-results, <-results
	if a.out.Code != "" {
		a, b = b, a
	}
	if a.err != nil || b.err != nil || a.out.ChannelID != p.ChannelID || b.out.Code != "reminder_stale" || b.out.ChannelID != "" {
		t.Fatal(a, b)
	}
}

func TestReminderLimit(t *testing.T) {
	var now atomic.Int64
	now.Store(guideTestNow.UnixMilli())
	s, u, p := reminderFixture(t, &now)
	ctx := t.Context()
	state, err := readReminders(ctx, s.o.DB, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	marks := make([]reminderMark, 200)
	for n := range marks {
		marks[n] = reminderMark{ID: randomID(), ProgrammeID: randomID(), ChannelID: p.ChannelID, Start: p.Start, End: p.End}
	}
	if err := state.commit(ctx, s.o.DB, u.ID, nil, marks...); err != nil {
		t.Fatal(err)
	}
	if out, err := s.Reminders(ctx, u, frontend.ReminderRequest{Action: "put", ProgrammeID: p.ID}); err != nil || out.Code != "reminder_limit" {
		t.Fatal(out, err)
	}
}

func TestReminderClaimDeadline(t *testing.T) {
	var now atomic.Int64
	now.Store(guideTestNow.UnixMilli())
	s, u, p := reminderFixture(t, &now)
	ctx := t.Context()
	db := s.o.DB
	state, err := readReminders(ctx, db, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	m, err := s.newReminder(ctx, u, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := state.commit(ctx, db, u.ID, nil, m); err != nil {
		t.Fatal(err)
	}
	// Admission began on time, but the deadline passed waiting for the writer.
	if err := state.commitBefore(ctx, db, u.ID, m.expires, m.expires(), []string{m.ID}); err != errReminderConflict {
		t.Fatal(err)
	}
	after, err := readReminders(ctx, db, u.ID)
	if err != nil || after.revision != 1 || len(after.marks) != 1 {
		t.Fatal(after, err)
	}
}

func TestReminderResponseDeadline(t *testing.T) {
	start := guideTestNow
	item := frontend.ReminderItem{StartsAt: start, ExpiresAt: start.Add(time.Minute), Mode: "switch"}
	out := frontend.ReminderResult{Items: []frontend.ReminderItem{item}}
	finishReminders(&out, start)
	if out.Now != start || out.Items[0].Mode != "ask" {
		t.Fatal(out)
	}
	finishReminders(&out, item.ExpiresAt)
	if len(out.Items) != 0 {
		t.Fatal(out)
	}
}

func TestReminderPartialReplacement(t *testing.T) {
	var now atomic.Int64
	now.Store(guideTestNow.UnixMilli())
	s, u, p := reminderFixture(t, &now)
	ctx := t.Context()
	m, err := s.newReminder(ctx, u, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Emulate a replaced guide row before the import has completed.
	m.Original.Title = "Previous listing"
	m.Mode, m.Device = "switch", "tv"
	state, err := readReminders(ctx, s.o.DB, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = state.commit(ctx, s.o.DB, u.ID, nil, m); err != nil {
		t.Fatal(err)
	}
	now.Store(p.Start.Add(-time.Minute).UnixMilli())
	out, err := s.Reminders(ctx, u, frontend.ReminderRequest{Action: "answer", ID: m.ID, Revision: 1, Answer: "watch", Device: "tv"})
	if err != nil || out.Code != "reminder_stale" || len(out.Items) != 1 || out.Items[0].Mode != "ask" || !out.Items[0].Uncertain {
		t.Fatal(out, err)
	}
}
