package playback

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// reweighingResolver chooses again the way Auto does: the best candidate now,
// but the open copy for a title that is only resumed.
type reweighingResolver struct{ *fakeResolver }

func (r reweighingResolver) RecheckPreparedAuto(ctx context.Context, req core.ResolveRequest, open *core.Resolution) (*core.Resolution, error) {
	if req.ResumePlayback {
		return open, nil
	}
	return r.Resolve(ctx, req)
}

func TestRaisedQualityChoosesAgain(t *testing.T) {
	limited := func(kbps, height int) core.ClientCaps {
		caps := defaultCaps("app")
		caps.MaxBitrateKbps, caps.MaxHeight = kbps, height
		return caps
	}
	for name, tc := range map[string]struct {
		before, after core.ClientCaps
		watched       bool // mid-film, with a saved position
		resumed       bool // the session itself began with a saved position
		same          bool // Auto still chooses the copy that is open
		want          string
	}{
		"a higher bitrate":      {before: limited(4000, 1080), after: limited(20000, 1080), want: "big"},
		"no bitrate limit":      {before: limited(4000, 1080), after: limited(0, 1080), want: "big"},
		"a higher picture":      {before: limited(0, 720), after: limited(0, 1080), want: "big"},
		"mid-film":              {before: limited(4000, 1080), after: limited(20000, 1080), watched: true, want: "big"},
		"after a resume":        {before: limited(4000, 1080), after: limited(20000, 1080), resumed: true, want: "big"},
		"the same limits":       {before: limited(4000, 1080), after: limited(4000, 1080), want: "small"},
		"Auto keeps its choice": {before: limited(4000, 1080), after: limited(20000, 1080), same: true, want: "small"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, []*fakeRelease{mkv("small", 1<<30, 136*time.Minute), mkv("big", 2<<30, 136*time.Minute)}, []string{"small", "big"})
			h.m.deps.Resolver = reweighingResolver{h.resolver}
			press := func(caps core.ClientCaps) *core.PlaySession {
				ps, err := h.m.Prepare(core.WithExplicitPlay(t.Context()), owner, movieKey, caps)
				if err != nil {
					t.Fatal(err)
				}
				return ps
			}
			if tc.resumed {
				h.state.set(owner.ID, movieKey, 40*time.Minute)
			}
			first := press(tc.before)
			if tc.watched {
				h.state.set(owner.ID, movieKey, 40*time.Minute)
			}
			if !tc.same {
				h.resolver.mu.Lock()
				slices.Reverse(h.resolver.candidates)
				h.resolver.mu.Unlock()
			}
			ps := press(tc.after)
			if got := ps.Resolution.Release.ID; got != tc.want {
				t.Fatalf("after the change Play took %s, want %s", got, tc.want)
			}
			if tc.want == "small" && ps.ID != first.ID {
				t.Fatal("the session was replaced although its copy stays")
			}
			asked := h.resolver.callCount()
			if again := press(tc.after); again.ID != ps.ID || h.resolver.callCount() != asked {
				t.Fatalf("the next request took session %s after %d more searches", again.ID, h.resolver.callCount()-asked)
			}
		})
	}
}
