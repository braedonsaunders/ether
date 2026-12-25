package livetv

import (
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
		if _, err := s.ImportSource(ctx, Source{ID: id, Name: id, Playlist: m3uFixture(id + "1=" + id + " one", id + "2=" + id + " two")}); err != nil {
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
	if err != nil || len(window.Channels) != 4 {
		t.Errorf("the guide beside a damaged source: %d channels, %v", len(window.Channels), err)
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
