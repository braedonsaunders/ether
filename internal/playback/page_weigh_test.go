package playback

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// askedResolver takes the copy played last until its search has named a better one.
type askedResolver struct {
	weighingResolver
	named   atomic.Bool
	entered chan struct{}
	ends    chan struct{}
}

func (r *askedResolver) PreparedLeads(context.Context, core.ResolveRequest, *core.Resolution, bool) bool {
	return !r.named.Load()
}
func (r *askedResolver) SearchEnd(*core.Title) <-chan struct{} {
	if r.entered != nil {
		close(r.entered)
	}
	return r.ends
}

// A page opened right after a restart knows only the copy played last. It must change to the
// better one whenever its search names that, not only if the page itself has to wait for it.
func TestAPageFindsTheBetterCopy(t *testing.T) {
	for _, when := range []string{"the search has just ended", "a search still runs", "the page prepares the old copy meanwhile"} {
		t.Run(when, func(t *testing.T) {
			h := newHarness(t, []*fakeRelease{mkv("r1", 2<<20, 90*time.Minute), mkv("r2", 2<<20, 90*time.Minute)}, []string{"r1", "r2"}, withPlaybackDB)
			r := &askedResolver{}
			r.weighingResolver = weighingResolver{h.resolver, func(_ context.Context, prepared *core.Resolution) *core.Resolution {
				if !r.named.Load() {
					return prepared
				}
				next := *prepared
				next.Release.ID, next.NZB = "r2", []byte("nzb-r2")
				return &next
			}}
			h.m.deps.Resolver = r
			caps := defaultCaps("phone")
			if err := h.m.Remember(t.Context(), owner, epKey, caps, &core.Resolution{Release: core.Release{ID: "r1", Name: "Boundary.Bay.S01E01.1080p.WEB-DL.H.264-GRP"}, NZB: []byte("nzb-r1")}); err != nil {
				t.Fatal(err)
			}
			page := core.PrewarmOptions{Reason: core.PrewarmDetail, PlayIntent: true, MetadataOnly: true}
			id := identity{userID: owner.ID, clientID: caps.ClientID, key: epKey, surface: h.m.playbackSurface(string(caps.Protocol))}
			searched := func(*core.Title) <-chan struct{} { return nil }
			switch when {
			case "the search has just ended":
				searched = func(*core.Title) <-chan struct{} {
					r.named.Store(true)
					return nil
				}
			case "a search still runs":
				r.entered, r.ends = make(chan struct{}), make(chan struct{})
			default:
				r.named.Store(true)
				var begun atomic.Bool
				h.m.deps.SeasonRevealer = func(core.RatingKey) { // on the way of every preparation
					if !begun.Swap(true) {
						h.m.prewarm(t.Context(), owner, epKey, caps, page, true, false, nil)
					}
				}
			}
			if !h.m.weighPage(owner, caps, epKey, false, searched) {
				t.Fatal("page did not start comparing copies")
			}
			h.m.mu.Lock()
			done := h.m.pageWeighs[id].done
			h.m.mu.Unlock()
			if r.entered != nil {
				select {
				case <-r.entered:
					r.named.Store(true)
					close(r.ends)
				case <-done:
					t.Fatal("comparison finished before checking the running search")
				}
			}
			<-done
			h.m.mu.Lock()
			warm := h.m.warm[id]
			h.m.mu.Unlock()
			if warm != nil {
				<-warm.done
			}
			if _, shown, _ := h.m.WarmProbeRelease(owner, caps, epKey); shown != "r2" {
				t.Fatalf("the page prepared %q, want r2", shown)
			}
		})
	}
}
