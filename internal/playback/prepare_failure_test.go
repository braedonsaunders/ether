package playback

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

type failedPlayResolver struct {
	core.Resolver
	pool       string
	tries      int
	generation uint64
	invalidate func()
}

func (r *failedPlayResolver) CandidateRevision(*core.Title) (string, bool) { return r.pool, true }
func (r *failedPlayResolver) SourceGeneration() uint64                     { return r.generation }
func (r *failedPlayResolver) Resolve(context.Context, core.ResolveRequest) (*core.Resolution, error) {
	r.tries++
	if r.invalidate != nil {
		r.invalidate()
		r.invalidate = nil
	}
	return nil, core.ErrNoCopyFound
}

func TestFailedPlaySelectionChanges(t *testing.T) {
	h := newHarness(t, nil, nil)
	r := &failedPlayResolver{Resolver: h.resolver, pool: "first"}
	h.m.deps.Resolver = r
	caps := defaultCaps("one")
	caps.Protocol = "plex"
	ctx := t.Context()
	try := func(user *core.User, title core.RatingKey, pick string, want int) {
		t.Helper()
		for range 2 {
			_, err := h.m.PrepareWithin(ctx, 0, user, title, caps, pick, pick != "")
			if err == nil || r.tries != want {
				t.Fatalf("pick=%q: %v, %d resolves, want %d", pick, err, r.tries, want)
			}
		}
	}
	try(owner, movieKey, "", 1)
	try(friend, movieKey, "", 2)
	try(owner, movie2, "", 3)
	try(owner, movieKey, "a", 4)
	try(owner, movieKey, "b", 5)
	caps.ClientID = "two"
	try(owner, movieKey, "", 6)
	caps.MaxBitrateKbps = 2500
	try(owner, movieKey, "", 7)
	h.m.SetConfig(h.cfg)
	try(owner, movieKey, "", 8)
	r.pool = "another release"
	try(owner, movieKey, "", 9)
	h.m.InvalidateTitle(movieKey)
	try(owner, movieKey, "", 10)
	caps.VideoCodecs = append(caps.VideoCodecs, "hevc")
	try(owner, movieKey, "", 11)
	ctx = core.WithSourceDecision(ctx, core.SourceDecision{Options: core.DecideOptions{DirectPlay: true}})
	try(owner, movieKey, "", 12)
	ctx = core.WithSourceDecision(ctx, core.SourceDecision{Options: core.DecideOptions{DirectStream: true}})
	try(owner, movieKey, "", 13)
	r.generation++ // local files changed
	try(owner, movieKey, "", 14)
	r.invalidate = func() { h.m.InvalidateTitle(movie3) }
	_, _ = h.m.PrepareWithin(ctx, 0, owner, movie3, caps, "", false)
	try(owner, movie3, "", 16)
	ctx = core.WithSourceDecision(ctx, core.SourceDecision{Options: core.DecideOptions{DirectStream: true, BurnSubtitles: true}})
	try(owner, movie3, "", 17)
	ctx = core.WithSourceDecision(ctx, core.SourceDecision{Options: core.DecideOptions{DirectStream: true, BurnSubtitles: true, SubtitleStream: 3}})
	try(owner, movie3, "", 18)
}

func TestRememberOnlyFinalPrepareFailures(t *testing.T) {
	for _, cause := range []error{io.EOF, core.ErrJobsBusy, core.ErrDebridThrottled, core.ErrSourceAuth, core.ErrBudgetExhausted} {
		if finalPrepareFailure(releasesFailed(1, cause, false)) {
			t.Errorf("remembered a failed open: %v", cause)
		}
	}
	for _, err := range []error{core.ErrNotAvailable, core.ErrNoCopyFound, core.ErrCopyGone, core.ErrReleaseRejected,
		core.ErrArchiveUnstreamable, core.ErrVideoTranscodingDisabled, pinnedOpenError(core.Release{}, core.ErrNoUsableFile)} {
		if !finalPrepareFailure(err) {
			t.Errorf("forgot %v", err)
		}
	}
	for _, err := range []error{context.Canceled, context.DeadlineExceeded, core.ErrJobsBusy, core.ErrPrepareSlow, core.ErrPreparing,
		core.ErrEncoderPending, core.ErrStreamLimit, core.ErrIndexerHostBusy, core.ErrDownloadQueued, core.ErrDownloadLimit,
		core.ErrBudgetExhausted, core.ErrSourceUnavailable, core.ErrNotCached,
		&core.PickedVersionError{Cause: core.ErrSourceUnavailable}, pinnedOpenError(core.Release{}, core.ErrSourceUnavailable), core.ErrLocalRootOffline, core.ErrDebridAuth, core.ErrPlaybackSourceTimeout} {
		if finalPrepareFailure(errors.Join(core.ErrNotAvailable, err)) {
			t.Errorf("remembered %v", err)
		}
	}
}

func TestFailedKindPlay(t *testing.T) {
	h := newHarness(t, nil, nil)
	caps := defaultCaps("one")
	caps.Protocol = "plex"
	opens := 0
	in := core.KindInput{Title: &core.Title{Key: pluginKindKey, Type: core.TypeMovie}, Open: func(context.Context) (core.MediaSource, error) {
		opens++
		return nil, core.ErrNotAvailable
	}}
	for i, source := range []string{"first", "second"} {
		in.SourceID = source
		for range 2 {
			_, err := h.m.PrepareKind(t.Context(), owner, in, caps)
			if !errors.Is(err, core.ErrNotAvailable) || opens != i+1 {
				t.Fatalf("source=%s opens=%d err=%v", source, opens, err)
			}
		}
	}
}
