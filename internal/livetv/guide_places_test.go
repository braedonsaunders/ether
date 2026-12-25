package livetv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// guidePlacesService has the channel "ordinary" and n more whose guides are held
// up until gate closes.
func guidePlacesService(t *testing.T, n int, gate chan struct{}) (*Service, *startupCatalog, []Channel) {
	t.Helper()
	db, err := store.OpenMemory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	now := time.Now().UTC().Truncate(time.Second)
	var stuck []Channel
	for i := range n + 1 {
		c := testChannel()
		c.ID, c.Number, c.Epoch = fmt.Sprint("stuck-", i), fmt.Sprint(i+1), now
		key := core.MovieKey(int64(10 + i))
		if i == n {
			c.ID, key = "ordinary", core.MovieKey(2)
		}
		c.Items = []Item{{Key: key, Title: c.ID, DurationMS: 3600000}}
		b, _ := json.Marshal(c)
		if _, err := db.ExecContext(t.Context(), `INSERT INTO livetv_channels(id,data) VALUES(?,?)`, c.ID, string(b)); err != nil {
			t.Fatal(err)
		}
		if i < n {
			stuck = append(stuck, c)
		}
	}
	catalog := &startupCatalog{gate: gate}
	s, err := New(Options{DB: db, Now: func() time.Time { return now }, Catalog: catalog, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	return s, catalog, stuck
}

// TestSomebodyWaitingPassesGuidesMadeInTheBackground: both places for background
// work are held up, and the guide somebody asks for already stands behind them.
func TestSomebodyWaitingPassesGuidesMadeInTheBackground(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := make(chan struct{})
		s, catalog, stuck := guidePlacesService(t, 7, gate)
		defer s.Close()
		defer close(gate)
		ordinary, err := s.Channel(t.Context(), "ordinary")
		if err != nil {
			t.Fatal(err)
		}
		// A listing has every guide made and waits for none.
		if _, _, err := s.withWarmVirtual(t.Context(), append(stuck, ordinary)); err != nil {
			t.Fatal(err)
		}
		// A recording plan waits for them, but nobody waits for it.
		plan, stop := context.WithCancel(ForBackgroundGuide(t.Context()))
		defer stop()
		go s.withVirtualGuide(plan, stuck) //nolint:errcheck // it ends with plan
		synctest.Wait()
		if n := catalog.active.Load(); n != guidePrepPlaces {
			t.Fatalf("%d guides are made in the background, want %d", n, guidePrepPlaces)
		}
		began := time.Now()
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/guide?channels=ordinary", nil))
		if w.Code != http.StatusOK || time.Since(began) >= time.Second {
			t.Fatalf("the guide somebody waits for: %d after %s", w.Code, time.Since(began))
		}

		// A guide in time shows what it has after a few seconds. Without that mark
		// a missing channel is an error, never an empty one.
		began = time.Now()
		ps, err := s.GuideForChannels(core.WithGuideInTime(t.Context()), &core.User{IsOwner: true}, began, began.Add(2*time.Hour), []string{"stuck-0", "ordinary"})
		if err != nil || len(ps) == 0 || time.Since(began) != guideAnswerWait {
			t.Fatalf("a guide with a channel that is held up: %d programmes after %s, %v", len(ps), time.Since(began), err)
		}
		for _, p := range ps {
			if p.ChannelID != "ordinary" {
				t.Errorf("a programme of %s", p.ChannelID)
			}
		}
		// A guide that is kept, and one that is read page by page, never lack one.
		began = time.Now()
		all := []Channel{stuck[0], ordinary}
		if _, err := s.GuideForChannels(t.Context(), &core.User{IsOwner: true}, began, began.Add(2*time.Hour), []string{"stuck-0", "ordinary"}); !errors.Is(err, core.ErrPreparing) || time.Since(began) <= guideAnswerWait {
			t.Errorf("a guide that is kept: %v after %s", err, time.Since(began))
		}
		if err := s.ScanGuide(core.WithGuideInTime(t.Context()), &core.User{IsOwner: true}, all, began, began.Add(2*time.Hour), time.Time{}, false, func(Programme) error { return nil }); !errors.Is(err, core.ErrPreparing) {
			t.Errorf("a guide read page by page: %v", err)
		}

		// The schedule before is shown while a new one is made, but not to a viewer
		// with an age limit.
		s.virtualGuide.mu.Lock()
		before := *s.virtualGuide.entries["ordinary"]
		before.epoch--
		s.virtualGuide.entries["stuck-0"] = &before
		s.virtualGuide.mu.Unlock()
		for _, viewer := range []*core.User{{IsOwner: true}, {ID: 5, MaxContentRating: "PG"}} {
			ready, err := s.showableGuides(t.Context(), viewer, []Channel{stuck[0], stuck[1]})
			if err != nil || ready["stuck-1"] || ready["stuck-0"] != viewer.IsOwner {
				t.Errorf("age limit %q: %v, %v", viewer.MaxContentRating, ready, err)
			}
		}

		// What many people wait for has a limit too, and one channel takes one place.
		ctx, cancel := context.WithCancel(t.Context())
		for _, c := range stuck {
			for range 3 {
				go s.withVirtualGuide(ctx, []Channel{c}) //nolint:errcheck // it ends with ctx
			}
		}
		synctest.Wait()
		if n := catalog.active.Load(); n != guidePrepPlaces+guidePeoplePlaces {
			t.Errorf("%d guides are made at once, want %d", n, guidePrepPlaces+guidePeoplePlaces)
		}
		cancel()
		synctest.Wait()
	})
}

// TestPlacedGuideIsToldThatSomebodyWaits: another server makes the guides. It
// counts a guide as background work until somebody waits for it.
func TestPlacedGuideIsToldThatSomebodyWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &Service{}
		s.o.PlacedGuide = func(ctx context.Context, id string) (PlacedGuideSnapshot, error) {
			if IsBackgroundGuide(ctx) {
				<-ctx.Done()
				return PlacedGuideSnapshot{}, ctx.Err()
			}
			return PlacedGuideSnapshot{Built: time.Now()}, nil
		}
		wanted, done := make(chan struct{}), make(chan error, 1)
		go func() {
			_, err := s.placedGuide(t.Context(), "one", wanted)
			done <- err
		}()
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("the background answer came: %v", err)
		default:
		}
		close(wanted)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if _, err := s.placedGuide(t.Context(), "one", wanted); err != nil {
			t.Fatal(err)
		}
	})
}
