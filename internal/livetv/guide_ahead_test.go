package livetv

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// After a start the guides of the owner's channels are made for people who may come. While
// somebody waits for another page they stand back. The guide of a channel that is missing on
// a page, or that somebody opens, is made at once, and in the end all are.
func TestGuidesMadeAheadStandBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := make(chan struct{})
		s, catalog, channels := guidePlacesService(t, 4, gate)
		defer s.Close()
		defer close(gate)
		defer store.CountPeople(s.o.DB, func() bool { return true })()
		made := func(want int64, what string) {
			t.Helper()
			time.Sleep(100 * time.Millisecond) // it looks a hundred times a second
			synctest.Wait()
			if n := catalog.active.Load(); n != want {
				t.Fatalf("%s: %d guides are made, want %d", what, n, want)
			}
		}
		ahead := context.WithValue(t.Context(), preparedAheadKey{}, true)
		if _, _, err := s.withWarmVirtual(ahead, channels); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Second)
		made(0, "somebody waits for another page")

		// A Home reads what is on now. It doesn't wait, but the channel is missing on it.
		if _, _, err := s.withWarmVirtual(t.Context(), channels[:1]); err != nil {
			t.Fatal(err)
		}
		made(1, "a page lacks the first channel")
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		go s.withVirtualGuide(ctx, channels[1:2]) //nolint:errcheck // it ends with ctx
		made(2, "somebody opens the second channel")
		time.Sleep(guideStandsBack)
		synctest.Wait()
		if n := len(s.virtualGuide.prepSem); n != guidePrepPlaces {
			t.Errorf("after %s work ahead uses %d places, want all %d", guideStandsBack, n, guidePrepPlaces)
		}
	})

	for name, tc := range map[string]struct {
		come func(*Service)
		made int64
	}{
		"nobody comes": {func(*Service) {}, 0},
		"a Home waits for the channels that are worked out": {func(s *Service) { s.missGuides() }, 1},
		"the guides that somebody watches are made again": {func(s *Service) {
			s.noteVirtualGuideDemand("stuck-0", false) // the worker makes it, who waits for nobody
		}, 1},
		"all the while somebody waits for something else": {func(*Service) { time.Sleep(guideStandsBack) }, 1},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				gate := make(chan struct{})
				s, catalog, channels := guidePlacesService(t, 1, gate)
				defer s.Close()
				defer close(gate)
				defer store.CountPeople(s.o.DB, func() bool { return true })()
				if _, _, err := s.withWarmVirtual(context.WithValue(t.Context(), preparedAheadKey{}, true), channels); err != nil {
					t.Fatal(err)
				}
				tc.come(s)
				time.Sleep(100 * time.Millisecond)
				synctest.Wait()
				if n := catalog.active.Load(); n != tc.made {
					t.Errorf("%d guides are made, want %d", n, tc.made)
				}
			})
		})
	}
}

// The check that is made ahead tells the guides it needs that nobody is there, until
// somebody with a page open asks for the same.
func TestCheckAheadIsForAPersonOnceSomebodyAsks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := make(chan struct{})
		s, catalog, _ := guidePlacesService(t, 3, gate)
		defer s.Close()
		defer close(gate)
		var waits atomic.Bool
		waits.Store(true)
		defer store.CountPeople(s.o.DB, waits.Load)()
		ctx, owner := core.WithLiveApp(t.Context(), "plex"), &core.User{ID: 1, IsOwner: true}
		prepare, stop := context.WithCancel(ctx)
		defer stop()
		go s.PrepareHome(prepare, owner) //nolint:errcheck // it ends with prepare
		time.Sleep(3 * time.Second)
		synctest.Wait()
		if n := catalog.active.Load(); n != 0 {
			t.Fatalf("%d guides are made ahead while somebody waits", n)
		}
		page := core.WithHomeWorkPending(ctx, func() {})
		if _, _, err := s.HomeOnNow(page, owner, s.o.Now(), s.o.Now().Add(time.Hour), 12); err != nil {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		if n := catalog.active.Load(); n == 0 {
			t.Error("a Home lacks the channels, and their guides stand back all the same")
		}
	})
}
