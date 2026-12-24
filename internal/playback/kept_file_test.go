package playback

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// fileResolver judges a file that a release names by itself.
type fileResolver struct {
	*fakeResolver
	marked  []string // release and file
	blocked map[string]bool
}

func (r *fileResolver) MarkUnreadable(_ context.Context, rel core.Release, _ []byte, _ string) error {
	r.marked = append(r.marked, rel.ID+" "+rel.FileName)
	return nil
}

func (r *fileResolver) KeptFileBlocked(_ context.Context, rel core.Release) (blocked, named bool) {
	return r.blocked[rel.FileName], rel.FileName != ""
}

func (r *fileResolver) LocalReleaseBlocked(id string) bool { return r.isBad(id) }

func (r *fileResolver) isBad(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, bad := r.bad[id]
	return bad
}

// What cannot be read is marked with the file that the release names, also where there
// is no document any more. A release that names a file is judged by that and not by the
// marks of its ID.
func TestFilesOfOneRelease(t *testing.T) {
	r := &fileResolver{fakeResolver: newFakeResolver("next"), blocked: map[string]bool{"two.mkv": true}}
	h := newHarness(t, nil, nil, func(h *harness, _ *Options) { h.testResolver = r })
	post := core.Release{ID: "post"}
	one, two := post, post
	one.FileName, two.FileName = "one.mkv", "two.mkv"
	key := movieKey
	_ = h.m.ReplaceWarmSource(t.Context(), owner, key, core.ClientCaps{ClientID: "c"}, two, 0, time.Hour, core.ErrArticleMissing)
	h.m.markBad(post, nil, "broken")
	if len(r.marked) < 2 || r.marked[0] != "post two.mkv" || r.marked[1] != "post " {
		t.Errorf("marked %q", r.marked)
	}
	if err := r.MarkBad(t.Context(), "post", "broken"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		rel  core.Release
		want bool
	}{{post, true}, {one, false}, {two, true}} {
		if got := h.m.releaseBlocked(t.Context(), tc.rel); got != tc.want {
			t.Errorf("%q: blocked %v", tc.rel.FileName, got)
		}
		if got := h.m.titleReleaseRejected(t.Context(), core.MovieKey(2), tc.rel); got != tc.want {
			t.Errorf("%q: rejected %v", tc.rel.FileName, got)
		}
	}
}
