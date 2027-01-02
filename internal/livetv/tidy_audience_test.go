package livetv

import (
	"context"
	"errors"
	"github.com/braedonsaunders/ether/internal/core"
	"testing"
)

func TestTidyHeadingAudience(t *testing.T) {
	ctx := t.Context()
	s := testService(t, Options{})
	if _, err := s.ImportSource(ctx, Source{ID: "harbor", Name: "Harbor", Playlist: m3uFixture("a=--- Harbor ---", "b=UK| Willow HD")}); err != nil {
		t.Fatal(err)
	}
	owner := ownerUser()
	before, err := s.AllowedChannels(ctx, owner)
	if err != nil || len(before) != 2 {
		t.Fatal(len(before), err)
	}
	c := before[0]
	if c.GuideID != "a" {
		c = before[1]
	}
	active, cancel := context.WithCancel(ctx)
	defer cancel()
	ss := &session{ctx: active, cancel: cancel, ready: true, info: SessionInfo{ID: "here", Channel: c, UserID: owner.ID}}
	s.mu.Lock()
	s.sessions["here"] = ss
	s.mu.Unlock()
	defer func() { s.mu.Lock(); delete(s.sessions, "here"); s.mu.Unlock() }()
	req := tidyRequest{Action: "clean", All: true}
	applyGroupRule(t, s, req)
	inventory, err := s.ChannelSummaries(ctx)
	if err != nil || len(inventory) != 2 {
		t.Fatal("inventory", len(inventory), err)
	}
	for _, app := range Apps {
		q := core.WithLiveApp(ctx, app)
		rows, err := s.AllowedChannels(q, owner)
		if err != nil || len(rows) != 1 || rows[0].Name != "Willow" {
			t.Errorf("%s listing %d %v", app, len(rows), err)
		}
		if _, err := s.AllowedChannel(q, owner, c.ID); !errors.Is(err, core.ErrNotFound) {
			t.Errorf("%s direct %v", app, err)
		}
	}
	host := liveTVHost{s: s}
	if _, err := host.Channel(ctx, c.ID); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("frontend direct %v", err)
	}
	if all, err := host.AllChannels(ctx, ownerUser()); err != nil || len(all) != 1 {
		t.Errorf("frontend rows %d %v", len(all), err)
	}
	if err := s.AllowedSessionChannelCached(ctx, owner, c.ID, "here", nil); err != nil {
		t.Error("running stream", err)
	}
	if _, err := s.mayWatch(ctx, ss, owner); err != nil {
		t.Error("running recheck", err)
	}
	cancel()
	if err := s.AllowedSessionChannelCached(ctx, owner, c.ID, "here", nil); !errors.Is(err, core.ErrNotFound) {
		t.Error("closed", err)
	}
	req.Restore = true
	applyGroupRule(t, s, req)
	if rows, err := s.AllowedChannels(ctx, owner); err != nil || len(rows) != 2 {
		t.Fatal("restore", len(rows), err)
	}
}
