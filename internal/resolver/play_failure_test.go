package resolver

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
)

func TestFailedPlayNamesTheOwnersBlock(t *testing.T) {
	t.Run("for this title", func(t *testing.T) { testFailedPlayNamesTheOwnersBlock(t, matrixTitle().Key) })
	t.Run("for every title", func(t *testing.T) { testFailedPlayNamesTheOwnersBlock(t, 0) })
}

func testFailedPlayNamesTheOwnersBlock(t *testing.T, blockedFor core.RatingKey) {
	t.Helper()
	ctx := core.WithExplicitPlay(context.Background())
	title := matrixTitle()
	idx := &fakeIndexer{releases: []core.Release{
		rel("good", "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-GRP", 8000),
		rel("bad", "The.Signal.1999.720p.WEB-DL.DDP5.1.H.264-GRP", 4000),
		rel("cam", "The.Signal.1999.1080p.CAM.x264-GRP", 2000),
	}}
	svc := New(idx, fakeHealth{unhealthy: map[string]bool{"bad": true}}, nil, testCfg(), Options{})
	defer svc.Close()
	if _, err := svc.Block(ctx, BlockRequest{ReleaseID: "good", Name: "good", TitleKey: blockedFor}, ""); err != nil {
		t.Fatal(err)
	}
	_, err := svc.Resolve(ctx, core.ResolveRequest{Title: title, Client: webCaps()})
	if !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("err = %v, want ErrNotAvailable", err)
	}
	p := events.PlaybackSessionFailedPayload{Error: err.Error()}
	p.SetPlaybackFailureReason(err, title)
	want := "No playable copy left (3 found). Blocked by the owner: 1, Cinema recordings not allowed: 1, Failed to open: 1"
	if p.Reason != want {
		t.Fatalf("reason = %q, want %q", p.Reason, want)
	}
}

func TestExplainPlayFailure(t *testing.T) {
	blocked := CandidateTrace{ReleaseID: "a", Rejected: true, Reason: blockedByOwnerReason}
	cam := CandidateTrace{ReleaseID: "b", Rejected: true, Reason: camNotAllowed}
	profile := &core.NoProfileReleaseError{Profile: "4K"}
	for _, tc := range []struct {
		name       string
		err        error
		candidates []CandidateTrace
		want       string
	}{
		{"nothing found", core.ErrNotAvailable, nil, ""},
		{"another failure", core.ErrStreamLimit, []CandidateTrace{blocked}, ""},
		{"only the profile", profile, []CandidateTrace{cam}, ""},
		{"profile and a block", profile, []CandidateTrace{cam, blocked}, "No playable copy left (2 found). Blocked by the owner: 1, Cinema recordings not allowed: 1"},
		{"every kind", fmt.Errorf("x: %w", core.ErrSourceUnavailable), []CandidateTrace{
			blocked, cam,
			{ReleaseID: "c", Rejected: true, Reason: releasepolicy.PostedBeforeHomeRelease},
			{ReleaseID: "d", Rejected: true, Attempted: true, err: core.ErrNotCached},
			{ReleaseID: "e", Rejected: true, Attempted: true, err: core.ErrSourceUnavailable},
			{ReleaseID: "f", Rejected: true, Reason: "size too small for runtime"},
			{ReleaseID: "g"},
			{ReleaseID: "a"}, // ranked again without a verdict
		}, "No playable copy left (7 found). Blocked by the owner: 1, Cinema recordings not allowed: 1, Likely fake: 1, Not ready to play yet: 1, Failed to open: 1, Ruled out by other rules: 1, Not tried: 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := explainPlayFailure(tc.err, tc.candidates)
			if !errors.Is(err, tc.err) || err.Error() != tc.err.Error() {
				t.Fatalf("error = %v, want the text and cause of %v", err, tc.err)
			}
			got := ""
			var owner interface{ PlaybackOwnerReason() string }
			if errors.As(err, &owner) {
				got = owner.PlaybackOwnerReason()
			}
			if got != tc.want {
				t.Fatalf("reason = %q, want %q", got, tc.want)
			}
		})
	}
	if err := explainPlayFailure(core.ErrNotAvailable, []CandidateTrace{blocked}); !bareNotAvailable(err) {
		t.Fatal("a plain not-available error no longer reads as one")
	}
}
