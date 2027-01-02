package livetv

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestGuideWakesSlot(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 29, 11, 0, 0, 0, time.UTC)
	clock := &testClock{now: now}
	s := testService(t, Options{Now: clock.Now})
	src := Source{ID: "arena", Name: "Arena", Playlist: m3uFixture("a=PPV 01: TBA", "b=PPV 02: TBA"), Guide: `<tv>
<channel id="a"><display-name>Arena A</display-name></channel>
<channel id="b"><display-name>Arena B</display-name></channel>
<programme channel="a" start="20261229120000 +0000" stop="20261229130000 +0000"><title>Winter final</title><rating><value>TV-MA</value></rating></programme>
<programme channel="a" start="20261229130000 +0000" stop="20261229140000 +0000"><title>Spring final</title><rating><value>TV-PG</value></rating></programme>
<programme channel="b" start="20261229110000 +0000" stop="20261229150000 +0000"><title>Offline</title></programme>
</tv>`}
	if _, err := s.ImportSource(ctx, src); err != nil {
		t.Fatal(err)
	}
	cs, err := s.Channels(ctx)
	if err != nil || len(cs) != 2 {
		t.Fatal(err)
	}
	c := cs[0]
	d := tidyDraft{tidyPolicy: tidyPolicy{Schedule: []tidyGroup{{SourceID: src.ID, Group: c.Group}}}}
	preview, err := s.tidyChannels(ctx, d, false)
	if err != nil || len(preview.Rows) != 2 || preview.Rows[0].NextName != "Winter final" {
		t.Errorf("preview %v %v", preview, err)
	}
	if _, err := s.tidyChannels(ctx, d, true); err != nil {
		t.Fatal(err)
	}
	check := func(u *core.User, title string) {
		t.Helper()
		rows, err := s.AllowedChannels(ctx, u)
		if err != nil {
			t.Fatal(err)
		}
		if title == "" {
			if len(rows) != 0 {
				t.Fatalf("unexpected %s", rows[0].Name)
			}
			return
		}
		if len(rows) != 1 || rows[0].Name != title || rows[0].ID != c.ID {
			t.Fatalf("wanted %s, got %d rows", title, len(rows))
		}
	}
	check(ownerUser(), "Winter final")
	if got, err := s.AllowedChannel(ctx, ownerUser(), c.ID); err != nil || got.Name != "Winter final" {
		t.Fatal(got.Name, err)
	}
	if got, err := s.Frontend().AllChannels(ctx, ownerUser()); err != nil || len(got) != 1 || got[0].Name != "Winter final" {
		t.Fatal(len(got), err)
	}
	if got, err := s.GuideWindowForChannels(ctx, ownerUser(), now, now.Add(3*time.Hour), []string{c.ID}); err != nil || len(got.Channels[0].Programmes) != 2 {
		t.Fatal("window", err)
	}
	check(&core.User{ID: 82, MaxContentRating: "TV-PG"}, "")
	ps, err := s.GuideForChannels(ctx, ownerUser(), now, now.Add(3*time.Hour), []string{c.ID})
	if err != nil || len(ps) != 2 || ps[0].GuideGap || ps[1].GuideGap {
		t.Fatal(len(ps), err)
	}
	clock.Set(now.Add(2 * time.Hour))
	check(ownerUser(), "Spring final")
	clock.Set(now.Add(4*time.Hour + time.Minute)) // a finished game stays an hour
	check(ownerUser(), "")
}

func TestPersonalLineupBoundary(t *testing.T) {
	now := time.Date(2026, 10, 18, 10, 59, 59, 0, time.UTC)
	clock := &testClock{now: now.Add(-time.Hour)}
	s := testService(t, Options{Now: clock.Now})
	s.tidyIndex.Store(&tidyLookup{edges: []int64{now.Unix() + 1}})
	clock.Set(now)
	viewer := &core.User{ID: 7}
	other := &core.User{ID: 8}
	before := s.LineupChangedFor(other)
	s.personalPlanned(viewer.ID, now)
	first := s.LineupChangedFor(viewer)
	s.personalPlanned(viewer.ID, now)
	warm := s.LineupChangedFor(viewer)
	if !warm.After(first) || s.LineupChangedFor(other) != before {
		t.Fatal("personal revisions", first, warm)
	}
	clock.Set(now.Add(2 * time.Second))
	edge := s.LineupChangedFor(viewer)
	if !edge.After(warm) || s.LineupChangedFor(viewer) != edge {
		t.Errorf("event boundary %v -> %v", warm, edge)
	}
	s.bumpLineup()
	saved := s.LineupChangedFor(viewer)
	if !saved.After(edge) {
		t.Errorf("save %v -> %v", edge, saved)
	}
	s.latchProgramme(Programme{ChannelID: "slot", ID: "sub", Start: now, End: now.Add(time.Hour)})
	changed := s.LineupChangedFor(viewer)
	if !changed.After(saved) || s.LineupChangedFor(viewer) != changed {
		t.Errorf("substitution %v -> %v", saved, changed)
	}
	s.personalPlanned(viewer.ID, now)
	if !s.LineupChangedFor(viewer).After(changed) {
		t.Error("global stamp masked personal plan")
	}
}
