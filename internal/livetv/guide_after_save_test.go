package livetv

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A change that is saved is reported as saved, also when the guide can't be made anew
// right after it: that may be another channel's fault, and the worker tries it again.
func TestASavedChangeIsNotReportedAsFailed(t *testing.T) {
	ctx := t.Context()
	s := testService(t, Options{})
	c, err := s.SaveChannel(ctx, testChannel())
	if err != nil {
		t.Fatal(err)
	}
	now := s.o.Now()
	if _, err := s.Guide(ctx, &core.User{ID: 1, IsOwner: true}, now, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		`ALTER TABLE livetv_title_lengths RENAME TO livetv_title_lengths_gone`,
		`UPDATE livetv_channel_epoch SET generation=generation+1`,
	} {
		if _, err := s.o.DB.ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.refreshVirtualGuideIfWarm(ctx); err == nil {
		t.Fatal("the guide was made in spite of the fault this test needs")
	}
	off := false
	if n, err := s.UpdateChannels(ctx, ChannelBatch{IDs: []string{c.ID}, Enabled: &off}); err != nil || n != 1 {
		t.Fatalf("switched off: %d, %v", n, err)
	}
	if c, err = s.Channel(ctx, c.ID); err != nil || c.Enabled {
		t.Fatalf("still on air: %v", err)
	}
	if err := s.SavePolicy(ctx, Policy{UserID: 2}); err != nil {
		t.Fatal(err)
	}
}

type goneShows struct{ core.Catalog }

func (goneShows) Grandchildren(context.Context, core.RatingKey) ([]core.Title, error) {
	return nil, core.ErrNotFound
}

// A series that no longer exists keeps the episodes a channel has of it.
func TestASeriesThatIsGoneKeepsItsEpisodes(t *testing.T) {
	s := testService(t, Options{})
	s.o.Catalog = goneShows{}
	kept := []Item{{Key: core.EpisodeKey(1, 1, 1), DurationMS: 1320000}}
	items, err := s.expandProgramSource(t.Context(), &ProgramSource{Kind: "show", ShowKey: core.ShowKey(1), Items: kept}, 0)
	if err != nil || len(items) != 1 {
		t.Fatalf("%+v, %v", items, err)
	}
	if _, err := s.expandProgramSource(t.Context(), &ProgramSource{Kind: "show", ShowKey: core.ShowKey(1)}, 0); err == nil {
		t.Fatal("a new channel accepted a series that doesn't exist")
	}
}
