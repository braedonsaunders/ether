package app

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/livetv"
)

func TestColdPlexLiveHomeSettlesDuringOverlappingCatalogueRequests(t *testing.T) {
	now := time.Date(2026, 2, 19, 12, 0, 0, 0, time.UTC)
	a := setupTestAppConfigured(t, true, Options{fixtureNow: func() time.Time { return now }}, nil)
	if a.sqliteReadGate == nil {
		t.Skip("SQLite catalogue request tracking required")
	}
	ctx := core.WithLiveApp(t.Context(), "plex")
	live := surfaceLiveTV{app: a, surface: "plex"}
	first := &core.User{ID: 7, IsOwner: true}
	second := &core.User{ID: 8}
	if err := a.livetv.SavePolicy(ctx, livetv.Policy{UserID: second.ID, Restricted: true}); err != nil {
		t.Fatal(err)
	}
	channel, err := a.livetv.SaveChannel(ctx, livetv.Channel{
		ID: "news", Name: "News", Number: "1", Kind: "iptv", Enabled: true,
		GuideID: "news-guide", GuideSourceID: "guide", StreamURL: "https://example.invalid/news",
	})
	if err != nil {
		t.Fatal(err)
	}
	programme := livetv.Programme{
		ID: "current-news", ChannelID: channel.GuideID, Start: now.Add(-time.Hour), End: now.Add(time.Hour),
		Item: livetv.Item{Title: "Current news", Live: true},
	}
	body, err := json.Marshal(programme)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.ExecContext(ctx, `INSERT INTO livetv_programmes(source_id,channel_id,start_ms,end_ms,data) VALUES(?,?,?,?,?)`,
		channel.GuideSourceID, channel.GuideID, programme.Start.UnixMilli(), programme.End.UnixMilli(), string(body)); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	finishFirst := sync.OnceFunc(a.sqliteReadGate.ClientRequest())
	defer finishFirst()
	request := reqmemo.With(ctx)
	live.LiveHomeRevision(request, first)
	finishSecond := a.sqliteReadGate.ClientRequest()
	defer finishSecond()
	live.VisibleTo(ctx, second)

	if err := a.livetv.WaitForAppAvailability(ctx, first); err != nil {
		t.Fatalf("first Home availability with two active requests: %v", err)
	}
	pending := false
	request = core.WithHomeWorkPending(request, func() { pending = true })
	rows, err := live.LiveHomeShelves(request, first, now, 12, "live-new")
	row := rows["live-new"]
	if err != nil || pending || len(row.Channels) != 1 || row.Channels[0].ID != channel.ID || len(row.Programmes) != 1 {
		t.Fatalf("first Home live row: channels=%+v programmes=%+v pending=%t err=%v", row.Channels, row.Programmes, pending, err)
	}
	finishFirst()
	if err := a.livetv.WaitForAppAvailability(ctx, second); err != nil {
		t.Fatalf("second viewer availability without an idle gap: %v", err)
	}
	if live.VisibleTo(ctx, second) {
		t.Fatal("second viewer's restricted channel remained visible")
	}
}
