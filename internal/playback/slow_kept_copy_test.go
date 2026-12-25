package playback

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
)

// keptFirstResolver answers with the kept copy A alone, before it searches, or with
// what it remembers of an earlier play, where A stands beside others.
type keptFirstResolver struct {
	*fakeResolver
	payload    []byte
	remembered bool
}

func (r keptFirstResolver) Resolve(ctx context.Context, req core.ResolveRequest) (*core.Resolution, error) {
	res, err := r.fakeResolver.Resolve(ctx, req)
	if err != nil || res.Release.ID != "A" {
		return res, err
	}
	res.NZB = r.payload
	if !r.remembered {
		res.Alternates, res.KeptCopy = nil, true
	}
	return res, nil
}

func (r keptFirstResolver) KeptWith(_ *core.Title, rel core.Release) bool { return rel.ID == "A" }

// anyPayloadEngine opens a release by its id, whatever its payload is.
type anyPayloadEngine struct{ core.Engine }

func (e anyPayloadEngine) Open(ctx context.Context, id string, _ []byte) (core.MediaSource, error) {
	return e.Engine.Open(ctx, id, []byte("nzb-"+id))
}

// A kept copy that comes slowly has the time of an only copy, and nothing races it.
// Where that is not enough, the next press searches.
func TestSlowKeptCopy(t *testing.T) {
	const s = time.Second
	account := debrid.Payload{Provider: "rd", Kind: "realdebrid", InfoHash: strings.Repeat("b", 40), Path: "a.mkv", Size: 1, Held: true}.Encode()
	for _, kind := range []struct {
		name    string
		payload []byte
	}{{"on an account", account}, {"an NZB", []byte("nzb-A")}} {
		for _, tc := range []struct {
			name       string
			remembered bool
			watched    bool // half, and this copy
			exact      bool // it was remembered as the choice for this device
			kept       slowOpen
			want       string // "" when the first press ends without a film
			from, to   time.Duration
			marked     bool
		}{
			{name: "it needs 25 s", kept: slowOpen{arrives: 25 * s}, want: "A", from: 25 * s, to: 26 * s},
			{name: "remembered, it needs 25 s", remembered: true, kept: slowOpen{arrives: 25 * s}, want: "A", from: 25 * s, to: 26 * s},
			{name: "it arrives for longer than a Play lasts", kept: slowOpen{arrives: 200 * s}, from: 90 * s, to: 91 * s, marked: true},
			{name: "remembered, for longer than a Play lasts", remembered: true, kept: slowOpen{arrives: 200 * s}, from: 90 * s, to: 91 * s, marked: true},
			{name: "half watched, it needs 25 s", watched: true, kept: slowOpen{arrives: 25 * s}, want: "A", from: 25 * s, to: 26 * s},
			{name: "half watched, for longer than a Play lasts", watched: true, kept: slowOpen{arrives: 200 * s}, from: 90 * s, to: 91 * s, marked: true},
			{name: "the device's, for longer than a Play lasts", exact: true, kept: slowOpen{arrives: 200 * s}, from: 90 * s, to: 91 * s, marked: true},
			{name: "it brings nothing", kept: slowOpen{silent: true}, want: "B", from: 4 * s, to: 5 * s, marked: true},
		} {
			t.Run(kind.name+", "+tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					releases := []*fakeRelease{mkv("A", 20_000, time.Minute), mkv("B", 20_000, time.Minute)}
					h := newBubbleHarness(t, releases, []string{"A", "B"}, func(h *harness, _ *Options) {
						h.testEngine = &contextEngine{slowOpenEngine{anyPayloadEngine{h.engine}, map[string]slowOpen{"A": tc.kept, "B": {}}}}
						h.testResolver = keptFirstResolver{h.resolver, kind.payload, tc.remembered}
					})
					var mu sync.Mutex
					var fetched []string
					h.m.deps.FetchNZB = func(_ context.Context, r core.Release) ([]byte, error) {
						mu.Lock()
						defer mu.Unlock()
						fetched = append(fetched, r.ID)
						return []byte("nzb-" + r.ID), nil
					}
					caps := defaultCaps("slow-kept")
					caps.Protocol = "vela"
					if tc.watched {
						h.watchHalf(caps, "A", kind.payload)
					}
					exact := tc.exact
					press := func() (string, time.Duration, error) {
						began := time.Now()
						ctx, release := core.WithExplicitPlay(t.Context()), ""
						if exact {
							ctx, release = core.WithAutomaticVersion(ctx), "A"
						}
						ps, err := h.m.PrepareSurfaceWithin(ctx, 2*time.Minute, owner, movieKey, caps, release, exact)
						if err != nil {
							return "", time.Since(began), err
						}
						return ps.Resolution.Release.ID, time.Since(began), nil
					}
					got, took, err := press()
					if got != tc.want || took < tc.from || took > tc.to {
						t.Errorf("first press: %q after %s, %v; want %q after %s", got, took, err, tc.want, tc.from)
					}
					if tc.want == "" && !errors.Is(err, core.ErrPlaybackSourceTimeout) {
						t.Errorf("first press: %v, want the time limit", err)
					}
					mu.Lock()
					if tc.want != "B" && slices.Contains(fetched, "B") {
						t.Error("another release was fetched beside the kept copy")
					}
					mu.Unlock()
					h.m.mu.Lock()
					marked := false
					for k := range h.m.stalePrefers {
						marked = marked || k.release == "A"
					}
					h.m.mu.Unlock()
					if marked != tc.marked {
						t.Errorf("the kept copy is noted: %t, want %t", marked, tc.marked)
					}
					if tc.want != "" {
						return
					}
					exact = false // what a session asks after that
					if got, took, err := press(); got != "B" || took > 2*s {
						t.Errorf("second press: %q after %s, %v; want the other release at once", got, took, err)
					}
				})
			})
		}
	}
}

// watchHalf leaves a title that is half watched with this copy.
func (h *harness) watchHalf(caps core.ClientCaps, id string, payload []byte) {
	h.t.Helper()
	h.state.set(owner.ID, movieKey, 30*time.Second)
	rec := resumeRecord{userID: owner.ID, key: movieKey, releaseID: id, release: core.Release{ID: id, Name: id + ".mkv"}, profile: profileKey(h.m.selectProfile(caps, owner, movieKey)), size: 20_000, updatedAt: h.m.now()}
	if err := h.m.resume.save(h.t.Context(), rec, payload); err != nil {
		h.t.Fatal(err)
	}
}

// The film that is half watched goes on with its copy, also after that was noted. Only
// the kept one gives way then: nothing is tried beside it.
func TestNotedCopyOfAHalfWatchedFilm(t *testing.T) {
	for _, tc := range []struct {
		kept, noted bool
		want        string
	}{{true, false, "A"}, {true, true, "B"}, {false, true, "A"}} {
		synctest.Test(t, func(t *testing.T) {
			releases := []*fakeRelease{mkv("A", 20_000, time.Minute), mkv("B", 20_000, time.Minute)}
			h := newBubbleHarness(t, releases, []string{"B", "A"}, func(h *harness, _ *Options) {
				if tc.kept {
					h.testResolver = keptFirstResolver{h.resolver, []byte("nzb-A"), true}
				}
			})
			caps := defaultCaps("half")
			caps.Protocol = "vela"
			press := func() string {
				ps, err := h.m.PrepareSurfaceWithin(core.WithExplicitPlay(t.Context()), 2*time.Minute, owner, movieKey, caps, "", false)
				if err != nil {
					t.Fatal(err)
				}
				return ps.Resolution.Release.ID
			}
			h.watchHalf(caps, "A", []byte("nzb-A"))
			if tc.noted {
				h.m.noteTransientAttemptFailure(movieKey, &core.Title{Key: movieKey}, &core.Resolution{Release: core.Release{ID: "A", Name: "A.mkv"}}, context.DeadlineExceeded)
			}
			if got := press(); got != tc.want {
				t.Errorf("kept %t, noted %t: %q, want %q", tc.kept, tc.noted, got, tc.want)
			}
		})
	}
}
