package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv"
)

// atHome are two channels read on each server when both are there.
func (o *oneLinePair) atHome() (at [2][]string) {
	o.t.Helper()
	ids := [2]string{o.pair.apps[0].cluster.Self().ID, o.pair.apps[1].cluster.Self().ID}
	for _, channel := range o.channels {
		home := 0
		if livetv.ViewerRoute(channel, ids[1]) < livetv.ViewerRoute(channel, ids[0]) {
			home = 1
		}
		at[home] = append(at[home], channel)
	}
	if len(at[0]) < 2 || len(at[1]) < 2 {
		o.t.Fatalf("too few channels on a server: %d and %d", len(at[0]), len(at[1]))
	}
	return at
}

// open tunes a channel through one server for a device. The device has to get a
// list, never a refusal.
func (o *oneLinePair) openOn(server int, channel, device, when string) (stop func()) {
	_, stop = o.openSession(server, channel, device, when)
	return stop
}

func (o *oneLinePair) openSession(server int, channel, device, when string) (id string, stop func()) {
	t := o.t
	t.Helper()
	ctx := t.Context()
	s := surfaceLiveTV{app: o.pair.apps[server], surface: "plex"}
	info, err := s.TuneWithSession(ctx, o.viewer, channel, core.ClientCaps{ClientID: device}, device)
	if err != nil {
		t.Fatalf("%s: %v", when, err)
	}
	w := httptest.NewRecorder()
	s.ServePlaylist(w, httptest.NewRequestWithContext(ctx, "GET", "/live/index.m3u8", nil), info.ID, o.viewer)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "#EXTINF:") {
		t.Fatalf("%s: playlist %d %.180s", when, w.Code, w.Body.String())
	}
	return info.ID, func() {
		if err := s.Stop(context.WithoutCancel(ctx), info.ID, o.viewer); err != nil {
			t.Log(when, "stop:", err)
		}
	}
}

// A single sign-in with a limit of its own, on two servers: a viewer who changes
// the channel is never told that the line is busy, and the provider never counts
// more connections than the account has. With two connections, somebody else
// holds one throughout.
func TestASoleSignInChangesChannelOnACluster(t *testing.T) {
	for _, limit := range []int{1, 2} {
		for _, stop := range []bool{false, true} {
			for _, across := range []bool{false, true} {
				name := fmt.Sprintf("limit %d, %s, %s", limit, map[bool]string{false: "zap", true: "stop first"}[stop], map[bool]string{false: "one server", true: "across servers"}[across])
				t.Run(name, func(t *testing.T) {
					o := newOneLinePair(t, lineOptions{single: true, stream: true, lines: fmt.Sprint(limit), channels: 16})
					at := o.atHome()
					var other string
					if limit == 2 {
						id, stop := o.openSession(1, at[1][1], "other", "the other viewer")
						defer stop()
						other = id
					}
					a, b := at[0][0], at[0][1]
					if across {
						b = at[1][0]
					}
					within := func(when string) {
						t.Helper()
						if most := o.most.Load(); most > int32(limit) {
							t.Fatalf("%s: %d connections to the provider at once", when, most)
						}
					}
					door, last := 0, o.openOn(0, a, "tv", "the first channel")
					for n, channel := range []string{b, a, b} {
						when := fmt.Sprintf("change %d", n+1)
						if stop {
							last()
						}
						last = o.openOn(door, channel, "tv", when)
						within(when)
					}
					if other != "" && !o.pair.apps[1].livetv.Running(other) {
						t.Fatal("the other viewer's channel ended")
					}
					last()
				})
			}
		}
	}
}

// The same when the next viewer is another one, on the other server.
func TestASoleSignInGoesToTheNextViewer(t *testing.T) {
	for _, limit := range []int{1, 2} {
		for first := range 2 {
			t.Run(fmt.Sprintf("limit %d, first on %d", limit, first), func(t *testing.T) {
				o := newOneLinePair(t, lineOptions{single: true, stream: true, lines: fmt.Sprint(limit), channels: 16})
				at := o.atHome()
				if limit == 2 {
					defer o.openOn(first, at[first][1], "other", "the other viewer")()
				}
				o.openOn(first, at[first][0], "one", "the first viewer")()
				defer o.openOn(1-first, at[1-first][0], "two", "the next viewer")()
				if most := o.most.Load(); most > int32(limit) {
					t.Fatalf("%d connections to the provider at once", most)
				}
			})
		}
	}
}

// Two viewers of one channel, one at each server, take one connection.
func TestASoleSignInReadsAChannelOnce(t *testing.T) {
	for _, limit := range []int{1, 2} {
		for first := range 2 {
			t.Run(fmt.Sprintf("limit %d, first on %d", limit, first), func(t *testing.T) {
				o := newOneLinePair(t, lineOptions{single: true, stream: true, lines: fmt.Sprint(limit)})
				defer o.watch(first, "one")()
				defer o.watch(1-first, "two")()
				o.oneLine()
				if most := o.most.Load(); most != 1 {
					t.Fatalf("%d connections to the provider at once", most)
				}
			})
		}
	}
}

// An account that states no limit limits nothing: two channels, one read on each
// server.
func TestASoleSignInWithoutALimitLimitsNothing(t *testing.T) {
	o := newOneLinePair(t, lineOptions{single: true, stream: true, lines: "0", channels: 16})
	at := o.atHome()
	defer o.openOn(0, at[0][0], "one", "the first channel")()
	defer o.openOn(1, at[1][0], "two", "the second channel")()
	defer o.openOn(0, at[1][1], "three", "the third channel")()
	var places int
	if err := o.pair.apps[0].db.QueryRowContext(t.Context(), "SELECT count(*) FROM livetv_login_slots").Scan(&places); err != nil || places != 3 {
		t.Fatalf("%d places: %v", places, err)
	}
	until(t, "all three are read", func() bool { return o.open.Load() == 3 })
}

// A recording has a single sign-in's only connection: whoever opens another channel
// is told so, and the recording goes on.
func TestASoleSignInKeepsItsRecording(t *testing.T) {
	o := newOneLinePair(t, lineOptions{single: true, stream: true, lines: "1", channels: 16})
	o.record(0)
	o.recorded()
	at := o.atHome()
	for door := range 2 {
		for home := range 2 {
			channel := at[home][0]
			if channel == o.channel {
				channel = at[home][1]
			}
			s := surfaceLiveTV{app: o.pair.apps[door], surface: "plex"}
			device := fmt.Sprintf("tv %d %d", door, home)
			_, err := s.TuneWithSession(t.Context(), o.viewer, channel, core.ClientCaps{ClientID: device}, device)
			var holds *core.RecordingHoldsError
			if !errors.As(err, &holds) {
				t.Errorf("door %d, channel of %d: %v", door, home, err)
			}
		}
	}
	o.recorded()
	o.oneLine()
	if open, most := o.open.Load(), o.most.Load(); open != 1 || most != 1 {
		t.Fatalf("%d connections to the provider, at most %d", open, most)
	}
}

// A provider film takes the single sign-in's connection as soon as the channel is
// left, and gives it back to the next channel, whichever servers these are on.
func TestASoleSignInGoesToAFilmAndBack(t *testing.T) {
	for _, films := range []int{0, 1} {
		t.Run(fmt.Sprintf("film on %d", films), func(t *testing.T) {
			o := newOneLinePair(t, lineOptions{single: true, stream: true, lines: "1", channels: 16, films: true})
			at := o.atHome()
			for n, channel := range []string{at[0][0], at[1][0]} {
				o.openOn(n, channel, "tv", "the channel")()
				release, err := o.pair.apps[films].livetv.AcquireProvider(t.Context(), "limited")
				if err != nil {
					t.Fatalf("the film after a channel read on %d: %v", n, err)
				}
				o.refusedOn(n, at[n][1], "the channel while the film holds the line")
				release()
				o.openOn(n, at[n][1], "tv", "back to a channel")()
				if most := o.most.Load(); most > 1 {
					t.Fatalf("%d connections to the provider at once", most)
				}
			}
		})
	}
}

// refusedOn asks another device for a channel that must be refused.
func (o *oneLinePair) refusedOn(server int, channel, when string) {
	o.t.Helper()
	s := surfaceLiveTV{app: o.pair.apps[server], surface: "plex"}
	if _, err := s.TuneWithSession(o.t.Context(), o.viewer, channel, core.ClientCaps{ClientID: "other"}, "other"); !errors.Is(err, livetv.ErrProviderBusy) {
		o.t.Fatalf("%s: %v", when, err)
	}
}
