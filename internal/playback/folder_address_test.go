package playback

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// awayFilm is a film of a folder that a play reads from the folder's address.
type awayFilm struct {
	core.MediaSource // what the folder's file is as well
	back             atomic.Bool
	told             atomic.Int64
	stuck            bool // the folder's file doesn't open
}

func (f *awayFilm) FileIdentity() core.FileIdentity { return core.FileIdentity{Size: f.Size()} }
func (f *awayFilm) FolderFile() core.MediaSource {
	if f.back.Load() && !f.stuck {
		return f.MediaSource
	}
	return nil
}
func (f *awayFilm) ReadsAddress() bool { return !f.back.Load() }
func (f *awayFilm) LeaveAddress() {
	f.told.Add(1)
	f.back.Store(true)
}

func (f *awayFilm) AddressEnded() bool { return false }
func (f *awayFilm) OpenFile(context.Context) (core.MediaSource, error) {
	return f.MediaSource, nil
}

type markingResolver struct {
	stallFailoverResolver
	marks atomic.Int64
}

func (r *markingResolver) ObserveSourceDelivery(core.Release, float64) { r.marks.Add(1) }
func (r *markingResolver) ObserveSourceStall(core.Release, float64)    { r.marks.Add(1) }

// A play that suffers from the address of its folder goes back to the folder. It
// looks for no other copy, and nothing is held against this one.
func TestSlowFolderAddressGoesBackToTheFolder(t *testing.T) {
	for _, trouble := range []string{"slow", "stalls"} {
		for _, tc := range []struct {
			name  string
			film  *awayFilm
			stays bool
		}{
			{"from the address", &awayFilm{}, true},
			{"from the address, the folder doesn't open", &awayFilm{stuck: true}, false},
			{"from the folder", nil, false},
		} {
			for _, direct := range []bool{false, true} {
				name := trouble + ", " + tc.name + map[bool]string{false: ", converted", true: ", as it is"}[direct]
				t.Run(name, func(t *testing.T) {
					const dur = 1000 * time.Second
					h := newHarness(t, []*fakeRelease{mkv("local:film", 1_000_000_000, dur), mkv("SMALL", 200_000_000, dur)}, []string{"local:film", "SMALL"}, func(_ *harness, o *Options) { speedOpts(o) })
					for i := range h.resolver.candidates {
						h.resolver.candidates[i].Protocol = "direct"
					}
					ps := h.prepare(owner, movieKey, "folder-address")
					s := h.m.lookup(ps.ID)
					g := s.current()
					if tc.film != nil {
						tc.film = &awayFilm{MediaSource: g.src, stuck: tc.film.stuck}
						g.src = tc.film
					}
					s.mu.Lock()
					s.startupReady = true
					s.mu.Unlock()
					if direct {
						h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionDirectPlay})
						h.m.deps.HLSLookup = func(string) (core.HLSSession, bool) { return nil, false }
					} else {
						hls := &stallFailoverHLS{&fixedFormatHLS{fakeHLS: h.tr.addHLS(ps.ID)}}
						h.m.deps.HLSLookup = func(string) (core.HLSSession, bool) { return hls, true }
						h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionTranscode})
					}
					resolver := &markingResolver{stallFailoverResolver: stallFailoverResolver{Resolver: h.m.deps.Resolver, requests: make(chan core.ResolveRequest, 99)}}
					h.m.deps.Resolver = resolver
					for range 12 {
						h.clock.Advance(4 * time.Second)
						if trouble == "stalls" {
							s.mu.Lock()
							s.exp.events++
							s.mu.Unlock()
						} else if tc.film != nil && tc.film.back.Load() && !tc.film.stuck {
							feedFetches(s, 8, 1<<20, 10*time.Millisecond, h.clock.Now())
						} else {
							feedFetches(s, 2, 400_000, 1900*time.Millisecond, h.clock.Now())
						}
						h.m.checkSpeed(s, h.clock.Now())
						eventually(t, "the end of the look", func() bool {
							return !s.current().backgroundFailover.Load()
						})
						if tc.stays && tc.film.back.Load() {
							if trouble == "stalls" {
								break // more of them would be the folder's
							}
						}
					}
					looked := len(resolver.requests) > 0 || s.current() != g
					if tc.stays {
						if looked || resolver.marks.Load() > 0 || h.m.releaseNeedsStallVerification(movieKey, "local:film") {
							t.Errorf("looked for another copy: %v, held against this one: %d", looked, resolver.marks.Load())
						}
						if tc.film.told.Load() != 1 || !g.ownFile() {
							t.Errorf("sent back %d times, own file %v", tc.film.told.Load(), g.ownFile())
						}
					} else if !looked {
						t.Error("the trouble makes no play look for another copy")
					}
				})
			}
		}
	}
}

// Until there is a picture the start's own short limit counts. After that the
// player's reserve does.
func TestAddressPatienceFollowsThePlayer(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("local:film", 100_000_000, 100*time.Second)}, []string{"local:film"})
	ps := h.prepare(owner, movieKey, "patience")
	s := h.m.lookup(ps.ID)
	g := s.current()
	h.m.deps.HLSLookup = func(string) (core.HLSSession, bool) { return nil, false }
	if d := h.m.addressPatience(g); d != 0 {
		t.Errorf("before the picture: %v", d)
	}
	s.mu.Lock()
	s.exp.pictureAt = h.clock.Now()
	s.mu.Unlock()
	if d := h.m.addressPatience(g); d != addressPatienceMin {
		t.Errorf("with an unknown reserve: %v", d)
	}
	hls := &repairHLS{fakeHLS: h.tr.addHLS(ps.ID)}
	h.m.deps.HLSLookup = func(string) (core.HLSSession, bool) { return hls, true }
	for reserve, want := range map[time.Duration]time.Duration{
		0: addressPatienceMin, time.Second: time.Second, 5 * time.Second: addressPatienceMin, 7 * time.Second: 4 * time.Second, time.Minute: addressPatienceMax,
	} {
		hls.buffer = core.RecoveryBuffer{Position: 10 * time.Second, ReadyUntil: 10*time.Second + reserve}
		if d := h.m.addressPatience(g); d != want {
			t.Errorf("with a reserve of %v: %v, want %v", reserve, d, want)
		}
	}
}
