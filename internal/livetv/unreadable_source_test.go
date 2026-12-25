package livetv

import (
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A source whose stored data can't be opened, because it is damaged or its key is lost, is
// asked for once and not for each of its channels. The other sources go on. It is there
// again when it is written, or after a minute if it was the key that came back.
func TestASourceThatCannotBeOpenedIsAskedForOnce(t *testing.T) {
	now := time.Now().Truncate(time.Hour)
	var passed atomic.Int64
	s := testService(t, Options{Now: func() time.Time { return now.Add(time.Duration(passed.Load())) }})
	ctx := core.WithLiveApp(t.Context(), "plex")
	for _, id := range []string{"good", "bad"} {
		if _, err := s.ImportSource(ctx, Source{ID: id, Name: id, Playlist: m3uFixture(id+"1="+id+" one", id+"2="+id+" two"), Guide: xmltvFixture(6, id+"1="+id+" one", id+"2="+id+" two")}); err != nil {
			t.Fatal(err)
		}
	}
	var whole []byte
	if err := s.o.DB.QueryRowContext(ctx, `SELECT data FROM livetv_sources WHERE id='bad'`).Scan(&whole); err != nil {
		t.Fatal(err)
	}
	write := func(data []byte) {
		t.Helper()
		if _, err := s.o.DB.ExecContext(ctx, `UPDATE livetv_sources SET data=? WHERE id='bad'`, data); err != nil {
			t.Fatal(err)
		}
	}
	asked := func() (n int64, last error) {
		read, stats := store.WithQueryStats(ctx)
		for range 20 {
			_, last = s.sourceEntry(read, "bad")
		}
		return stats.Queries(), last
	}
	write([]byte(`{"id":"bad","auth":`))
	s.ExpireSourceCache()
	if n, err := asked(); n != 1 || err == nil {
		t.Errorf("%d questions for a damaged source, %v", n, err)
	}
	owner := &core.User{ID: 1, IsOwner: true}
	channels, err := s.AllowedChannels(ctx, owner)
	good := 0
	for _, c := range channels {
		if c.SourceID == "good" {
			good++
		}
	}
	if err != nil || good != 2 {
		t.Errorf("beside a damaged source: %d channels of the other, %v", good, err)
	}
	if _, _, err := s.OnNowN(ctx, owner, s.o.Now(), s.o.Now().Add(time.Hour), 10); err != nil {
		t.Errorf("On Now beside a damaged source: %v", err)
	}
	var ids []string
	all, err := s.Channels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range all {
		ids = append(ids, c.ID)
	}
	window, err := s.GuideWindowForChannels(ctx, owner, s.o.Now(), s.o.Now().Add(time.Hour), ids)
	ready := 0
	for _, c := range window.Channels {
		if c.State == GuideWindowReady {
			ready++
		}
	}
	if err != nil || ready != 4 {
		t.Errorf("the guide beside a damaged source: %d channels, %v", ready, err)
	}
	if out, _, err := s.ExportGuide(ctx, owner, s.o.Now(), s.o.Now().Add(time.Hour), nil); err != nil || len(out) != 4 {
		t.Errorf("the exported guide beside a damaged source: %d channels, %v", len(out), err)
	}
	write(whole)
	if n, err := asked(); n != 0 || err == nil {
		t.Errorf("within the minute: %d questions, %v", n, err)
	}
	passed.Store(int64(unreadableFor + time.Second))
	if n, err := asked(); n != 1 || err != nil {
		t.Errorf("after a minute: %d questions, %v", n, err)
	}
	write([]byte(`{`))
	s.ExpireSourceCache()
	asked()
	write(whole)
	s.forgetSourceAuth("bad") // as every write of Ether's own does
	if n, err := asked(); n != 1 || err != nil {
		t.Errorf("after it was written: %d questions, %v", n, err)
	}
}

// For a viewer with an age limit, the channels of a source that can't be opened are left out
// alike in the list, the guide and the exported guide: which of its groups are adult is not
// known then, although the owner gave the group a rating this viewer may see.
func TestAViewerWithALimitGetsNoChannelOfASourceThatCannotBeOpened(t *testing.T) {
	s := testService(t, Options{})
	ctx := core.WithLiveApp(t.Context(), "plex")
	var ids []string
	var rated OwnerGroup
	for _, source := range []string{"good", "bad"} {
		if _, err := s.ImportSource(ctx, Source{ID: source, Name: source, Playlist: "#EXTM3U\n" +
			"#EXTINF:-1 tvg-id=\"" + source + "1\" group-title=\"News\"," + source + " one\nhttp://example.invalid/" + source + "1\n" +
			"#EXTINF:-1 tvg-id=\"" + source + "2\" group-title=\"Lounge\"," + source + " two\nhttp://example.invalid/" + source + "2\n", Guide: xmltvFixture(6, source+"1="+source+" one", source+"2="+source+" two")}); err != nil {
			t.Fatal(err)
		}
		src, err := s.storedSourceByID(ctx, source)
		if err != nil {
			t.Fatal(err)
		}
		for i := range src.Groups {
			src.Groups[i].Adult = src.Groups[i].Name == "Lounge"
			rated.Groups = append(rated.Groups, OwnerGroupSource{SourceID: source, Name: src.Groups[i].Name})
		}
		data, err := s.encodeSource(src)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.o.DB.ExecContext(ctx, `UPDATE livetv_sources SET data=? WHERE id=?`, data, source); err != nil {
			t.Fatal(err)
		}
		s.forgetSourceAuth(source)
	}
	rated.ID, rated.Name, rated.UnratedRating = "all", "All", "TV-G"
	if err := s.SaveOwnerGroups(ctx, []OwnerGroup{rated}); err != nil {
		t.Fatal(err)
	}
	all, err := s.Channels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]string{}
	for _, c := range all {
		ids = append(ids, c.ID)
		names[c.ID] = c.Name
	}
	viewer := &core.User{ID: 7, MaxContentRating: "TV-PG"}
	check := func(when string, want ...string) {
		t.Helper()
		from, until := s.o.Now(), s.o.Now().Add(time.Hour)
		list, err := s.AllowedChannels(ctx, viewer)
		if err != nil {
			t.Fatal(err)
		}
		window, err := s.GuideWindowForChannels(ctx, viewer, from, until, ids)
		if err != nil {
			t.Fatal(err)
		}
		exported, _, err := s.ExportGuide(ctx, viewer, from, until, nil)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string][]string{}
		for _, c := range list {
			got["list"] = append(got["list"], c.Name)
		}
		for _, c := range window.Channels {
			if c.State == GuideWindowReady {
				got["guide"] = append(got["guide"], names[c.ChannelID])
			}
		}
		for _, c := range exported {
			got["export"] = append(got["export"], c.Name)
		}
		for _, where := range []string{"list", "guide", "export"} {
			slices.Sort(got[where])
			if !slices.Equal(got[where], want) {
				t.Errorf("%s, %s: %q, want %q", when, where, got[where], want)
			}
		}
	}
	check("both can be opened", "bad one", "good one")
	if _, err := s.o.DB.ExecContext(ctx, `UPDATE livetv_sources SET data=? WHERE id='bad'`, []byte(`{"id":"bad","auth":`)); err != nil {
		t.Fatal(err)
	}
	s.ExpireSourceCache()
	check("one can't be opened", "good one")
}
