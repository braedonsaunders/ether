package livetv

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func TestReminderImport(t *testing.T) {
	var now atomic.Int64
	now.Store(guideTestNow.UnixMilli())
	s, u, p := reminderFixture(t, &now)
	ctx := t.Context()
	refresh := func(offset time.Duration, episode string) {
		at := p.Start.Add(offset)
		guide := xmltvFixture(4, "news=News")
		for _, ts := range []time.Time{p.End, p.Start} {
			guide = strings.ReplaceAll(guide, ts.Format("20060102150405 -0700"), ts.Add(offset).Format("20060102150405 -0700"))
		}
		guide = strings.Replace(guide, at.Format("20060102150405 -0700")+"\" stop=\""+at.Add(time.Hour).Format("20060102150405 -0700")+"\"><title>news show</title>", at.Format("20060102150405 -0700")+"\" stop=\""+at.Add(time.Hour).Format("20060102150405 -0700")+"\"><title>news show</title><episode-num system=\"xmltv_ns\">0."+episode+".</episode-num>", 1)
		if _, err := s.ImportSource(ctx, Source{ID: "src", Name: "IPTV", Playlist: m3uFixture("news=News"), Guide: guide}); err != nil {
			t.Fatal(err)
		}
	}
	refresh(0, "2")
	out, err := s.Reminders(ctx, u, frontend.ReminderRequest{Action: "put", ProgrammeID: p.ID, Mode: "switch", Device: "tv"})
	if err != nil || out.Mark.ID == "" {
		t.Fatal(out, err)
	}
	if _, err := s.o.DB.Exec("INSERT INTO auth_users(id,username,title,active,created_at,updated_at) VALUES(1,'other','Other',1,0,0)"); err != nil {
		t.Fatal(err)
	}
	other, err := s.Reminders(ctx, &core.User{ID: 1}, frontend.ReminderRequest{Action: "put", ProgrammeID: p.ID})
	if err != nil || other.Mark.ID == "" {
		t.Fatal(other, err)
	}
	if _, err := s.o.DB.Exec("UPDATE auth_users SET active=0 WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	refresh(time.Minute, "2")
	// Explicit retry also catches the error when the inactive viewer comes last.
	if err := s.followReminders(ctx, "src"); err != nil {
		t.Fatal(err)
	}
	disabled, err := readReminders(ctx, s.o.DB, 1)
	if err != nil || !disabled.marks[other.Mark.ID].Start.Equal(p.Start) {
		t.Fatal(disabled, err)
	}
	state, err := readReminders(ctx, s.o.DB, u.ID)
	m := state.marks[out.Mark.ID]
	if err != nil || m.Uncertain || !m.Start.Equal(p.Start.Add(time.Minute)) || m.Revision <= out.Revision {
		t.Fatal(m, err)
	}
	refresh(time.Minute, "3")
	state, err = readReminders(ctx, s.o.DB, u.ID)
	if err != nil || !state.marks[m.ID].Uncertain {
		t.Fatal(state, err)
	}
}
func TestReminderNodes(t *testing.T) {
	var now atomic.Int64
	now.Store(guideTestNow.UnixMilli())
	s, u, p := reminderFixture(t, &now)
	changes := make(chan int64, 4)
	peer := testService(t, Options{DB: s.o.DB, RemindersChanged: func(id int64) { changes <- id }})
	hub := clusterbus.NewHub()
	s.SetBus(hub.Node("one"))
	peer.SetBus(hub.Node("two"))
	defer s.SetBus(nil)
	defer peer.SetBus(nil)
	if _, err := s.Reminders(t.Context(), u, frontend.ReminderRequest{Action: "put", ProgrammeID: p.ID}); err != nil {
		t.Fatal(err)
	}
	if id := <-changes; id != u.ID {
		t.Fatal(id)
	}
	hub.Resync("two")
	if id := <-changes; id != 0 {
		t.Fatal(id)
	}
}

func TestReminderGuideRemap(t *testing.T) {
	var now atomic.Int64
	now.Store(guideTestNow.UnixMilli())
	s, u, p := reminderFixture(t, &now)
	ctx := t.Context()
	stamp := func(at time.Time) string { return at.Format("20060102150405 -0700") }
	refresh := func(source string, offset time.Duration) {
		guide := `<tv><channel id="remote"><display-name>News</display-name></channel><programme channel="remote" start="` + stamp(p.Start.Add(offset)) + `" stop="` + stamp(p.End.Add(offset)) + `"><title>Episode</title><episode-num system="xmltv_ns">1.2.</episode-num></programme></tv>`
		if _, err := s.ImportSource(ctx, Source{ID: source, Name: source, Guide: guide}); err != nil {
			t.Fatal(err)
		}
	}
	remap := func(source string) {
		c, err := s.Channel(ctx, p.ChannelID)
		if err != nil {
			t.Fatal(err)
		}
		c.GuideSourceID, c.GuideID = source, "remote"
		if _, err = s.SaveChannel(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	refresh("first", 0)
	refresh("second", 0)
	remap("first")
	out, err := s.Reminders(ctx, u, frontend.ReminderRequest{Action: "put", ProgrammeID: p.ID, Mode: "switch", Device: "tv"})
	if err != nil || out.Mark.ID == "" {
		t.Fatal(out, err)
	}
	for n, source := range []string{"second", "first"} {
		remap(source)
		offset := time.Duration(n+1) * time.Minute
		refresh(source, offset)
		state, err := readReminders(ctx, s.o.DB, u.ID)
		m := state.marks[out.Mark.ID]
		if err != nil || m.Uncertain || !m.Start.Equal(p.Start.Add(offset)) || m.Device != "tv" || m.Mode != "switch" {
			t.Fatal(source, m, err)
		}
	}
}
