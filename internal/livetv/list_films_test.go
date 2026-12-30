package livetv

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// listFilms is one film of an app for lists, as the playback engine knows it.
type listFilms struct {
	core.Playback
	mu     sync.Mutex
	on     bool
	busy   bool
	leftAt time.Time // it counts as left from then on
	app    string
	idle   bool // nobody takes anything of it, whoever asks
	other  bool // another film of the viewer runs elsewhere; then two are allowed
	limit  int

	looks     int
	meanwhile func() // happens at the fourth look, while a press waits
}

func (f *listFilms) Session(string) (*core.PlaySession, bool) { return nil, false }
func (f *listFilms) Sessions() []*core.PlaySession {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.on {
		return nil
	}
	caps := iptvCaps("xtream", "film")
	caps.App = f.app
	all := []*core.PlaySession{{ID: "film", UserID: 1, ClientID: caps.ClientID, Client: caps}}
	if f.other {
		all = append(all, &core.PlaySession{ID: "other", UserID: 1, ClientID: "elsewhere", Client: core.ClientCaps{ClientID: "elsewhere"}})
	}
	return all
}
func (f *listFilms) FilmLeavers(viewer int64, ip string, _ time.Time) []core.FilmLeaver {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.looks++; f.looks == 4 && f.meanwhile != nil {
		f.meanwhile()
	}
	if !f.on || viewer != 1 || ip != "192.0.2.7" && (ip != "" || !f.idle) {
		return nil
	}
	return []core.FilmLeaver{{ID: "film", Client: "xtream-same-film", App: f.app, Busy: f.busy, LeftIn: max(0, time.Until(f.leftAt))}}
}
func (f *listFilms) EndFilmLeaver(ctx context.Context, id string, viewer int64, ip string, pressed time.Time) bool {
	left := f.FilmLeavers(viewer, ip, pressed)
	if ctx.Err() != nil || len(left) == 0 || left[0].Busy || left[0].LeftIn > 0 {
		return false
	}
	f.set(func() { f.on = false })
	return true
}
func (f *listFilms) set(change func()) { f.mu.Lock(); change(); f.mu.Unlock() }
func (f *listFilms) playing() bool     { f.mu.Lock(); defer f.mu.Unlock(); return f.on }

// limits are the ways to allow one stream: the viewer's, or that of the Xtream sign-in.
func (f *listFilms) limited(o Options, own bool) (Options, func(string) core.ClientCaps) {
	o.Playback, f.app = f, "list"
	o.StreamLimit = func(*core.User) int {
		if own {
			return 0
		}
		return max(1, f.limit)
	}
	return o, func(channel string) core.ClientCaps {
		caps := iptvCaps("xtream", channel)
		caps.App = "list"
		if own {
			caps.AppLimit = 1
		}
		return caps
	}
}

// Somebody goes from a film to a channel where one stream is allowed. The film ends for it
// once it was left, and never while something of it is on its way.
func TestAFilmThatWasLeftMakesPlaceForAChannel(t *testing.T) {
	o, media := strictMedia(t)
	for _, own := range []bool{false, true} {
		for name, film := range map[string]struct {
			busy bool
			in   time.Duration
			ends time.Duration // the request that is open ends then, broken off by the app
			ok   bool
		}{
			"left":              {ok: true},
			"left soon":         {in: 3 * time.Second, ok: true},
			"open":              {busy: true},
			"left as it starts": {busy: true, ends: 300 * time.Millisecond, ok: true},
		} {
			t.Run(fmt.Sprintf("own=%t/%s", own, name), func(t *testing.T) {
				t.Parallel()
				f := &listFilms{on: true, busy: film.busy, leftAt: time.Now().Add(film.in)}
				o, caps := f.limited(o, own)
				p := newStrictProvider(t, media, 1, http.StatusForbidden, 0)
				s := strictService(t, o, p, 1, false)
				if film.ends > 0 {
					time.AfterFunc(film.ends, func() { f.set(func() { f.busy = false }) })
				}
				began := time.Now()
				_, err := s.Tune(t.Context(), &core.User{ID: 1}, strictChannel(t, s, "C0"), caps("0"))
				t.Log("after", time.Since(began).Round(100*time.Millisecond), err)
				if film.ok != (err == nil) || !film.ok && !errors.As(err, new(*core.ViewerStreamLimitError)) {
					t.Error(err)
				}
				if f.playing() == film.ok {
					t.Errorf("the film plays: %t", f.playing())
				}
			})
		}
	}
}

// Somebody goes from a channel to a film where one stream is allowed. The film opens while
// the channel runs out, and is given up where that one turns out to be watched.
func TestAChannelThatWasLeftMakesPlaceForAFilm(t *testing.T) {
	o, media := strictMedia(t)
	for _, own := range []bool{false, true} {
		for _, watched := range []bool{false, true} {
			for _, broken := range []bool{false, true} {
				if watched && broken {
					continue
				}
				t.Run(fmt.Sprintf("own=%t/watched=%t/broken=%t", own, watched, broken), func(t *testing.T) {
					t.Parallel()
					f := &listFilms{}
					o, caps := f.limited(o, own)
					p := newStrictProvider(t, media, 1, http.StatusForbidden, 0)
					s := strictService(t, o, p, 1, false)
					channel, err := s.Tune(t.Context(), &core.User{ID: 1}, strictChannel(t, s, "C0"), caps("0"))
					if err != nil {
						t.Fatal(err)
					}
					stop := playsList(t.Context(), s, channel.ID, 1)
					defer stop()
					if !watched {
						stop()
					}
					began := time.Now()
					err = s.OpenFilm(t.Context(), &core.User{ID: 1}, caps("film"), func(ctx context.Context) error {
						t.Log("opens after", time.Since(began).Round(100*time.Millisecond))
						if broken {
							return core.ErrNotFound
						}
						if s.Running(channel.ID) && !core.PlaceLater(ctx) {
							t.Error("the film finds its viewer's place taken")
						}
						f.set(func() { f.on, f.busy = true, true })
						return nil
					})
					t.Log("after", time.Since(began).Round(100*time.Millisecond), err)
					switch {
					case watched:
						if !errors.As(err, new(*core.ViewerStreamLimitError)) || !s.Running(channel.ID) {
							t.Error("a channel that is watched", err)
						}
					case broken:
						if !errors.Is(err, core.ErrNotFound) {
							t.Error(err)
						}
					default:
						if err != nil || s.Running(channel.ID) {
							t.Error("the channel still runs, or no film", err)
						}
					}
				})
			}
		}
	}
}

// An app that names its device ends what it had by itself; its films go straight through.
func TestAFilmOfANamedAppIsNotHeldUp(t *testing.T) {
	s := testService(t, Options{StreamLimit: func(*core.User) int { return 1 }})
	opened := false
	if err := s.OpenFilm(t.Context(), &core.User{ID: 1}, strictCaps, func(ctx context.Context) error {
		opened = !core.PlaceLater(ctx)
		return nil
	}); err != nil || !opened {
		t.Fatal(opened, err)
	}
}

// One stream is allowed. A film as one file plays on another television of the same viewer
// and nobody takes anything of it any more: the newer press has its place, in every app. A
// film that somebody watches keeps it, and the press is told why.
func TestAFilmNobodyTakesMakesPlace(t *testing.T) {
	o, media := strictMedia(t)
	caps := func(protocol core.Protocol) core.ClientCaps {
		c := iptvCaps(protocol, "newer")
		c.Protocol, c.App, c.ClientIP = protocol, "another "+string(protocol), "192.0.2.9"
		return c
	}
	for _, protocol := range []core.Protocol{"xtream", "m3u", "stremio", "webdav", "plex"} {
		for _, press := range []string{"film", "channel"} {
			if protocol == "plex" && press == "film" || (protocol == "stremio" || protocol == "webdav") && press == "channel" {
				continue
			}
			for _, state := range []string{"idle", "idle soon", "watched", "taken again", "ends itself", "another ends", "given up"} {
				t.Run(fmt.Sprint(protocol, "/", press, "/", state), func(t *testing.T) {
					t.Parallel()
					ctx, hangUp := context.WithCancel(t.Context())
					defer hangUp()
					f := &listFilms{on: true, busy: true, idle: state != "watched"}
					switch state {
					case "idle soon":
						f.leftAt = time.Now().Add(3 * time.Second)
					case "taken again":
						f.leftAt, f.meanwhile = time.Now().Add(time.Hour), func() { f.idle = false }
					case "given up": // the app hangs up while its press waits
						f.leftAt, f.meanwhile = time.Now().Add(time.Hour), hangUp
					case "ends itself":
						f.leftAt, f.meanwhile = time.Now().Add(time.Hour), func() { f.on = false }
					case "another ends":
						f.limit, f.other = 2, true
						f.leftAt, f.meanwhile = time.Now().Add(3*time.Second), func() { f.other = false }
					}
					f.busy = f.busy && !f.idle
					o, _ := f.limited(o, false)
					s := strictService(t, o, newStrictProvider(t, media, 1, http.StatusForbidden, 0), 1, false)
					var err error
					if press == "channel" {
						_, err = s.Tune(ctx, &core.User{ID: 1}, strictChannel(t, s, "C0"), caps(protocol))
					} else {
						err = s.OpenFilm(ctx, &core.User{ID: 1}, caps(protocol), func(ctx context.Context) error {
							if len(f.Sessions()) >= max(1, f.limit) && !core.PlaceLater(ctx) {
								return &core.ViewerStreamLimitError{Limit: max(1, f.limit), InUse: len(f.Sessions())}
							}
							return nil
						})
					}
					if gets := state != "watched" && state != "taken again" && state != "given up"; gets != (err == nil) || f.playing() == (gets && state != "another ends") || err != nil && !errors.Is(err, core.ErrStreamLimit) && state != "given up" {
						t.Errorf("%v, the older film plays: %t", err, f.playing())
					}
				})
			}
		}
	}
}
