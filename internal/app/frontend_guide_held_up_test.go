package app

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/livetv"
)

// heldUpCatalog answers for one film only when gate closes.
type heldUpCatalog struct {
	core.Catalog
	gate, asked chan struct{}
}

func (c heldUpCatalog) Get(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	if key == core.MovieKey(1) {
		select {
		case c.asked <- struct{}{}:
		default:
		}
		select {
		case <-c.gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return &core.Title{Key: key, Type: core.TypeMovie, Title: "Film", Runtime: time.Hour}, nil
}

// Programs that fetch the guide as a file keep it for a day. It must not lack a
// channel because that one took longer than an app's guide waits for it.
func TestKeptGuideWaitsForAChannelThatIsHeldUp(t *testing.T) {
	a := setupTestAppConfigured(t, true, Options{}, nil)
	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	id, err := local.CreateViewer(t.Context(), "file", "password-1234")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.users.RefreshViewers(t.Context()); err != nil {
		t.Fatal(err)
	}
	catalog := heldUpCatalog{gate: make(chan struct{}), asked: make(chan struct{}, 1)}
	live, err := livetv.New(livetv.Options{DB: a.db, Catalog: catalog})
	if err != nil {
		t.Fatal(err)
	}
	previous := a.livetv
	a.livetv = live
	t.Cleanup(func() { a.livetv = previous; live.Close() })
	now := time.Now().UTC().Truncate(time.Hour)
	for n, name := range []string{"held-up", "ready"} {
		if _, err := live.SaveChannel(t.Context(), livetv.Channel{ID: name, Number: string(rune('1' + n)), Name: name, Kind: "virtual", Enabled: true, Epoch: now,
			Items: []livetv.Item{{Key: core.MovieKey(int64(n + 1)), Title: name, DurationMS: time.Hour.Milliseconds()}}}); err != nil {
			t.Fatal(err)
		}
	}
	type answer struct {
		rows []frontend.LiveProgramme
		err  error
	}
	got := make(chan answer, 1)
	go func() {
		rows, err := surfaceLiveTV{app: a, surface: "m3u"}.Guide(t.Context(), &core.Viewer{ID: id}, frontend.LiveGuideQuery{Channels: []string{"held-up", "ready"}, From: now, Until: now.Add(2 * time.Hour), Limit: 100, SkipImages: true})
		got <- answer{rows, err}
	}()
	<-catalog.asked
	select {
	case a := <-got: // slower is fine, a guide without the channel is not
		t.Fatalf("answered while a channel is held up: %d programmes, %v", len(a.rows), a.err)
	case <-time.After(4 * time.Second): // longer than an app's guide waits
	}
	close(catalog.gate)
	all := <-got
	seen := map[string]bool{}
	for _, p := range all.rows {
		seen[p.ChannelID] = true
	}
	if all.err != nil || !seen["held-up"] || !seen["ready"] {
		t.Fatalf("the whole guide: %v, %v", seen, all.err)
	}
}
