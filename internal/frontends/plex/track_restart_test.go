package plex

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

type exactRestartPlayback struct {
	*fakeVariantPlayback
	exactCalls []string
	exactErr   error
}

func (p *exactRestartPlayback) PrepareExactVariant(ctx context.Context, u *core.User, k core.RatingKey, caps core.ClientCaps, releaseID string) (*core.PlaySession, error) {
	p.mu.Lock()
	p.exactCalls = append(p.exactCalls, releaseID)
	p.mu.Unlock()
	if p.exactErr != nil {
		return nil, p.exactErr
	}
	return p.PrepareVariant(ctx, u, k, caps, releaseID)
}

// A subtitle change restarts playback (PUT part, stop, new decision). The
// restart is an Auto request whose fresh choice may be another release; it
// must reopen exactly the release that was playing.
func TestTrackChangeRestartKeepsWatchedRelease(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error  // of opening the watched release again
		took bool   // playback has taken another copy after the track change
		want string // empty: it is waited for
	}{
		{name: "watched release available", want: "rel-watched"},
		{name: "watched release unavailable", err: core.ErrNotAvailable, want: "rel-other"},
		{name: "watched release fails with an error of its own", err: errors.New("payload missing"), want: "rel-other"},
		{name: "usenet server down", err: errors.New("nntp 400 down"), want: "rel-other"},
		{name: "nothing of the watched release arrives", err: core.ErrPlaybackSourceTimeout, want: "rel-other"},
		{name: "nothing of the watched release arrives, told by playback", err: fmt.Errorf("%w: 1 releases failed (last: %w)", core.ErrNotAvailable, core.ErrPlaybackSourceTimeout), want: "rel-other"},
		{name: "the check of the watched release gets no answer", err: context.DeadlineExceeded, want: "rel-other"},
		{name: "watched release still arrives", err: core.ErrPlaybackSourceArriving},
		{name: "watched release still arrives, told by playback", err: fmt.Errorf("%w: 1 releases failed (last: %w)", core.ErrNotAvailable, core.ErrPlaybackSourceArriving)},
		{name: "database busy", err: errors.New("database is locked")},
		{name: "database busy, told by playback", err: fmt.Errorf("%w: %w", core.ErrPreparing, errors.New("database is locked"))},
		{name: "watched release opens slowly", err: core.ErrPrepareSlow},
		{name: "watched release is being prepared", err: core.ErrPreparing},
		{name: "playback has left the watched release", err: errors.New("payload missing"), took: true, want: "rel-other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testTrackChangeRestart(t, tc.err, tc.took, tc.want)
		})
	}
}

func testTrackChangeRestart(t *testing.T, openErr error, took bool, want string) {
	t.Helper()
	pb := &exactRestartPlayback{fakeVariantPlayback: &fakeVariantPlayback{fakePlayback: newFakePlayback(sampleInfo)}, exactErr: openErr}
	pb.resolution = &core.Resolution{Title: fightClub.Key, Release: core.Release{ID: "rel-watched"}}
	f := newVariantFixture(t, pb)
	decision := "/video/:/transcode/universal/decision?path=/library/metadata/" + fightClub.Key.String() + "&session=s1"
	if rec := f.get(t, decision); rec.Code != http.StatusOK || pb.prepared != 1 {
		t.Fatalf("first decision code=%d prepared=%d: %s", rec.Code, pb.prepared, rec.Body.String())
	}
	// Selection now prefers another release.
	pb.resolution = &core.Resolution{Title: fightClub.Key, Release: core.Release{ID: "rel-other"}}

	put := httptest.NewRequest(http.MethodPut, "/library/parts/"+fightClub.Key.String()+"?subtitleStreamID=0&allParts=1", nil)
	put.RemoteAddr = "192.168.1.50:51000"
	put.Header.Set("X-Plex-Token", ownerToken)
	put.Header.Set("X-Plex-Client-Identifier", "client-1")
	rec := httptest.NewRecorder()
	f.srv.ServeHTTP(rec, put)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT status %d: %s", rec.Code, rec.Body.String())
	}
	if took {
		pb.mu.Lock()
		for _, ps := range pb.sessions {
			ps.Resolution, ps.Failovers = pb.resolution, 1
		}
		pb.mu.Unlock()
	} else {
		for _, ps := range pb.Sessions() {
			pb.Stop(ps.ID)
		}
	}

	rec = f.get(t, decision)
	refused := rec.Code == http.StatusServiceUnavailable || // the app asks again
		rec.Code == http.StatusOK && strings.Contains(rec.Body.String(), `generalDecisionCode="2000"`) // the viewer presses again
	if refused != (want == "") || !refused && rec.Code != http.StatusOK {
		t.Fatalf("restart decision status %d: %s", rec.Code, rec.Body.String())
	}
	if took {
		if len(pb.exactCalls) != 0 {
			t.Fatalf("asks for the copy that playback has left: %v", pb.exactCalls)
		}
	} else if len(pb.exactCalls) != 1 || pb.exactCalls[0] != "rel-watched" {
		t.Fatalf("exact opens = %v, want one attempt at rel-watched", pb.exactCalls)
	}
	ps, ok := pb.SessionFor(ownerUser.ID, "client-1", fightClub.Key)
	if want == "" {
		if ok {
			t.Fatalf("gave up a copy that is only slow for %+v", ps)
		}
		return
	}
	if !ok || !ps.Resolution.MatchesVersion(want) {
		t.Fatalf("restart source = %+v, want %s", ps, want)
	}
}
