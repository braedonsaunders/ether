package livetv

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestEventDailyExports(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 29, 8, 0, 0, 0, time.UTC)
	clock := &testClock{now: now}
	s := testService(t, Options{Now: clock.Now})
	src := Source{ID: "arena", Name: "Arena", Playlist: m3uFixture("a=PPV 01: Winter Card | 29/12 19:00-21:00", "b=PPV 02: TBA", "c=PPV 03: TBA", "d=PPV 04: Night Card | 30/12 08:01-09:00"), Guide: `<tv>
 <channel id="b"><display-name>Arena B</display-name></channel>
 <programme channel="b" start="20261229180000 +0000" stop="20261229190000 +0000"><title>First game</title></programme>
 <programme channel="b" start="20261229190000 +0000" stop="20261229200000 +0000"><title>Second game</title></programme>
 </tv>`}
	if _, err := s.ImportSource(ctx, src); err != nil {
		t.Fatal(err)
	}
	cs, err := s.Channels(ctx)
	if err != nil || len(cs) != 4 {
		t.Fatal(err)
	}
	d := tidyDraft{tidyPolicy: tidyPolicy{Schedule: []tidyGroup{{SourceID: src.ID, Group: cs[0].Group}}}}
	if _, err := s.tidyChannels(ctx, d, true); err != nil {
		t.Fatal(err)
	}
	for _, app := range []string{"plex", "vela", "m3u", "xtream"} {
		clock.Set(now)
		request := core.WithLiveApp(ctx, app)
		list, err := s.AllowedChannels(request, ownerUser())
		if err != nil {
			t.Fatal(err)
		}
		if app == "plex" || app == "vela" {
			if len(list) != 0 {
				t.Fatal(app, len(list))
			}
			continue
		}
		if len(list) != 2 || list[0].Name != "Winter Card" || list[1].Name != "First game" {
			t.Fatalf("%s got %d", app, len(list))
		}
		channels, ps, err := s.ExportGuide(request, ownerUser(), now, now.Add(24*time.Hour), nil)
		if err != nil || len(channels) != 2 || len(ps) != 3 || ps[0].ChannelID != list[1].ID || ps[0].Start != now.Add(10*time.Hour) {
			t.Fatal(app, len(channels), len(ps), err)
		}
		clock.Set(now.Add(14*time.Hour + time.Minute)) // a finished game stays an hour
		list, err = s.AllowedChannels(request, ownerUser())
		if err != nil || len(list) != 1 || list[0].Name != "Night Card" {
			t.Fatal("expired", app, len(list), err)
		}
		if _, err := s.AllowedChannel(request, ownerUser(), cs[0].ID); err != nil {
			t.Fatal(err)
		}
	}
}
