package livetv

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func reminderFixture(t *testing.T, now *atomic.Int64) (*Service, *core.User, Programme) {
	t.Helper()
	ctx := t.Context()
	s := testService(t, Options{Now: func() time.Time { return time.UnixMilli(now.Load()).UTC() }})
	u := &core.User{ID: 2}
	if _, err := s.o.DB.Exec("INSERT INTO auth_users(id,username,title,active,created_at,updated_at) VALUES(?,'viewer','Viewer',1,0,0)", 2); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ImportSource(ctx, Source{ID: "src", Name: "IPTV", Playlist: m3uFixture("news=News"), Guide: xmltvFixture(4, "news=News")}); err != nil {
		t.Fatal(err)
	}
	ps, err := s.Guide(ctx, u, guideTestNow.Add(time.Hour), guideTestNow.Add(2*time.Hour))
	if err != nil || len(ps) != 1 {
		t.Fatal(ps, err)
	}
	return s, u, ps[0]
}
func TestReminderAccess(t *testing.T) {
	var now atomic.Int64
	now.Store(guideTestNow.UnixMilli())
	s, u, p := reminderFixture(t, &now)
	ctx := t.Context()
	m, err := s.newReminder(ctx, u, p.ID)
	if err != nil || m.ChannelID != p.ChannelID || m.Original.Title != p.Item.Title {
		t.Fatal(m, err)
	}
	m.Uncertain = true
	if _, err = s.reminderChannel(ctx, u, &m); err != nil {
		t.Fatal(err)
	}
	if err = s.SavePolicy(ctx, Policy{UserID: u.ID, Disabled: true}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.reminderChannel(ctx, u, &m); err == nil {
		t.Fatal("revoked access retained")
	}
	if _, err = s.newReminder(ctx, u, "missing"); !errors.Is(err, core.ErrNotFound) {
		t.Fatal(err)
	}
}
