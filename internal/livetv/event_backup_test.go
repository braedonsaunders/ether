package livetv

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// The same game at two providers backs each other up and is listed once, for
// whoever has the first of the two. It takes the same sides and the same start,
// with the day from the name or from the guide.
func TestScheduledSameGameAtTwoProviders(t *testing.T) {
	now := time.Date(2026, 12, 29, 13, 0, 0, 0, time.UTC)
	s := testService(t, Options{Now: func() time.Time { return now }})
	ctx := t.Context()
	put := func(source, name, guide string) {
		t.Helper()
		src := Source{ID: source, Name: source, Guide: guide,
			Playlist: fmt.Sprintf("#EXTM3U\n#EXTINF:-1 tvg-chno=%q tvg-id=%q group-title=\"Arena\",%s\nhttps://%s.invalid/play\n", map[string]string{"north": "412", "south": "413"}[source], source, name, source)}
		if _, err := s.ImportSource(ctx, src); err != nil {
			t.Fatal(err)
		}
	}
	rows := func() (first, second Channel) {
		t.Helper()
		cs, err := s.Channels(ctx)
		if err != nil || len(cs) != 2 {
			t.Fatal(err, len(cs))
		}
		slices.SortFunc(cs, func(a, b Channel) int { return len(a.SourceID) - len(b.SourceID) })
		if cs[0].SourceID != "north" {
			cs[0], cs[1] = cs[1], cs[0]
		}
		return cs[0], cs[1]
	}
	backups := func(c Channel) (n int) {
		for _, src := range c.StreamSources {
			if src.AutoFrom != "" {
				n++
			}
		}
		return n
	}
	const first = "PPV 01: Otters @ Comets | 29 Dec 14:00 UTC"
	put("north", first, "")
	for _, name := range []string{
		"EVENT 22: Comets v Otters | 30 Dec 14:00 UTC",
		"EVENT 22: Comets v Otters | 29 Dec 14:30 UTC",
		"EVENT 22: Otters Reserves @ Comets | 29 Dec 14:00 UTC",
		"EVENT 22: Comets v Otters | 29 Dec 14:00", // 14:00 where?
		"EVENT 22: Comets v Otters",                // no start anywhere
	} {
		put("south", name, "")
		if a, b := rows(); backups(a)+backups(b) != 0 || b.EventPrimary != "" {
			t.Fatalf("%q was taken for the same game", name)
		}
	}
	guide := `<tv><channel id="south"/><programme start="20261229140000 +0000" stop="20261229170000 +0000" channel="south"><title>Comets v Otters</title></programme></tv>`
	put("south", "EVENT 22: Comets v Otters", guide)
	if a, b := rows(); backups(a) != 1 || backups(b) != 1 || b.EventPrimary != a.ID || a.EventPrimary != "" {
		t.Fatalf("the day from the guide did not count: %+v %+v", a.StreamSources, b.StreamSources)
	}
	// The guide's programme has to be the game itself, and agree with the name.
	other := strings.ReplaceAll(guide, "Comets v Otters", "Otters Reserves v Comets")
	put("south", "EVENT 22: Comets v Otters", other)
	if _, b := rows(); backups(b) != 0 {
		t.Fatal("another side's game in the guide was taken for this one")
	}
	put("south", "EVENT 22: Comets v Otters | 29 Dec 09:17", guide)
	if _, b := rows(); backups(b) != 0 {
		t.Fatal("a time of day no zone explains was accepted")
	}
	// A time of day without a zone leaves the start to the guide.
	put("south", "EVENT 22: Comets v Otters | 29 Dec 09:00", guide)
	if _, b := rows(); backups(b) != 1 {
		t.Fatal("the guide did not give the start of a name without a zone")
	}
	put("south", "EVENT 22: Comets v Otters | 29 Dec 15:00 +01:00", "")
	a, b := rows()
	if backups(a) != 1 || backups(b) != 1 || b.EventPrimary != a.ID {
		t.Fatalf("no backup for the same game: %+v %+v", a.StreamSources, b.StreamSources)
	}
	listed := func() []string {
		t.Helper()
		cs, err := s.AllowedChannels(ctx, ownerUser())
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, c := range cs {
			ids = append(ids, c.ID)
		}
		return ids
	}
	if len(listed()) != 2 {
		t.Fatal("without the event schedule both channels stay listed")
	}
	preview, err := s.tidyChannels(ctx, tidyDraft{tidyPolicy: tidyPolicy{Schedule: []tidyGroup{{SourceID: "north", Group: "Arena"}, {SourceID: "south", Group: "Arena"}}}}, false)
	if err != nil || !slices.ContainsFunc(preview.Rows, func(r tidyRow) bool { return r.ID == b.ID && r.BackupFor == "412" }) {
		t.Fatal("the preview does not say which becomes the backup", err, preview.Rows)
	}
	p, err := readTidyPolicy(ctx, s.o.DB)
	if err != nil {
		t.Fatal(err)
	}
	p.Schedule = []tidyGroup{{SourceID: "north", Group: "Arena"}, {SourceID: "south", Group: "Arena"}}
	if _, err := s.tidyChannels(ctx, tidyDraft{tidyPolicy: p}, true); err != nil {
		t.Fatal(err)
	}
	if got := listed(); len(got) != 1 || got[0] != a.ID {
		t.Fatal("the game is not listed once", got)
	}
	// An app that hides the first one still lists the game, under the second.
	front, err := s.Channel(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	front.HiddenApps = []string{"plex"}
	if _, err := s.SaveChannel(ctx, front); err != nil {
		t.Fatal(err)
	}
	if cs, err := s.AllowedChannels(core.WithLiveApp(ctx, "plex"), ownerUser()); err != nil || len(cs) != 1 || cs[0].ID != b.ID {
		t.Fatal("the app that hides the first channel lost the game", err, cs)
	}
	// Whoever has only the second channel keeps it.
	viewer := ownerUser()
	viewer.ID, viewer.IsOwner = 9, false
	if err := s.SavePolicy(ctx, Policy{UserID: 9, Restricted: true, Channels: []string{b.ID}}); err != nil {
		t.Fatal(err)
	}
	cs, err := s.AllowedChannels(ctx, viewer)
	if err != nil || len(cs) != 1 || cs[0].ID != b.ID {
		t.Fatal("a viewer of the second channel lost the game", err, cs)
	}
}
