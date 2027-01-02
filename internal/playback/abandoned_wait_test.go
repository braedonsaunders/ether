package playback

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The app's wait ends when it drops the request. The time Ether keeps the
// finished preparation for a retry is not part of it.
func TestAbandonedPreparationReportsTheAppsOwnWait(t *testing.T) {
	for _, tc := range []struct {
		name    string
		wait    time.Duration
		another string // client that plays another title meanwhile
		failure string
	}{
		{"left at once", 200 * time.Millisecond, "", core.AppStoppedWaiting},
		{"left after a while", 3 * time.Second, "", core.AppStoppedWaiting},
		{"first try at a film while an episode is open", 200 * time.Millisecond, "tv", core.AppStoppedWaiting},
		{"gave up and chose another", 3 * time.Second, "tv", core.AppStoppedWaiting},
		{"another device plays", 200 * time.Millisecond, "tablet", core.AppStoppedWaiting},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				db := store.OpenTest(t)
				h := newBubbleHarness(t, []*fakeRelease{mkv("A", 10000, time.Minute)}, []string{"A"}, func(h *harness, o *Options) {
					h.db = db
					o.Now = time.Now
				})
				if tc.another != "" {
					caps := defaultCaps(tc.another)
					caps.Protocol = "plex"
					if _, err := h.m.Prepare(t.Context(), owner, epKey, caps); err != nil {
						t.Fatal(err)
					}
				}
				entered, release := make(chan struct{}), make(chan struct{})
				h.m.deps.Resolver = &playProbeFuncResolver{Resolver: h.resolver, fn: func(ctx context.Context, req core.ResolveRequest) (*core.Resolution, error) {
					close(entered)
					<-release
					return h.resolver.Resolve(ctx, req)
				}}
				stops := make(chan Event, 4)
				defer h.m.Subscribe(func(ev Event) {
					if ev.Kind == "stop" && ev.Session.Key == movieKey {
						stops <- ev
					}
				})()
				caps := defaultCaps("tv")
				caps.Protocol = "plex"
				request, drop := context.WithCancel(core.WithPlaybackDelivery(t.Context()))
				done := make(chan error, 1)
				go func() {
					_, err := h.m.PrepareSurface(request, owner, movieKey, caps, "", false)
					done <- err
				}()
				waitRetirementTest(t, entered, "source selection")
				time.Sleep(tc.wait)
				dropped := time.Now()
				drop()
				if err := <-done; !errors.Is(err, context.Canceled) {
					t.Fatalf("dropped request: %v", err)
				}
				close(release)
				var ev Event
				select {
				case ev = <-stops:
				case <-time.After(5 * time.Minute):
					t.Fatal("the preparation was never released")
				}
				failure := ""
				if ev.Session.Experience != nil {
					failure = ev.Session.Experience.StartFailure
				}
				if failure != tc.failure {
					t.Fatalf("stop = %+v, want failure %q", ev.Session.Experience, tc.failure)
				}
				if !ev.At.Equal(dropped) {
					t.Fatalf("recorded end is %v after the app left", ev.At.Sub(dropped))
				}
				if tc.failure != "" && ev.At.Sub(ev.Session.Experience.RequestedAt) != tc.wait {
					t.Fatalf("recorded wait = %v, want %v", ev.At.Sub(ev.Session.Experience.RequestedAt), tc.wait)
				}
			})
		})
	}
}
