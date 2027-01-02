package resolver

import (
	"cmp"
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// lateIndexer names one release after a while, and its slowest source answers
// long after Play has to start.
type lateIndexer struct {
	fakeIndexer
	name string
	at   time.Duration
}

func (i *lateIndexer) SearchWith(ctx context.Context, _ core.SearchRequest, arrived func([]core.Release)) ([]core.Release, error) {
	var found []core.Release
	if i.name != "" {
		time.Sleep(i.at)
		found = []core.Release{withParsed(rel("found", i.name, 8000))}
		arrived(found)
	}
	time.Sleep(20*time.Second - i.at)
	return found, ctx.Err()
}

// A copy that was prepared before Play and has a smaller picture than the viewer
// may have waits a moment for a larger one, not for the slowest indexer.
func TestPreparedAheadWaitsOnlyBrieflyForALargerPicture(t *testing.T) {
	const small, large = "The.Signal.1999.1080p.WEB-DL.H.264-OTHER", "The.Signal.1999.2160p.WEB-DL.H.265-GRP"
	for name, tc := range map[string]struct {
		found   string
		at      time.Duration
		earlier bool   // chosen by an earlier Play
		name    string // of the prepared copy
		want    string
		after   time.Duration
	}{
		"nobody answers in time":         {want: "ready", after: core.PreparedPatience},
		"only the same picture is named": {found: small, at: 200 * time.Millisecond, want: "ready", after: core.PreparedPatience},
		"a larger one is named":          {found: large, at: 200 * time.Millisecond, want: "found", after: 700 * time.Millisecond},
		"a larger one is named late":     {found: large, at: 3 * time.Second, want: "ready", after: core.PreparedPatience},
		"its name says less than it is":  {name: "The.Signal.1999.720p.WEB-DL.H.264-READY", want: "ready", after: core.PreparedPatience},
		// A remembered copy below the cutoff asks the indexers first.
		"an earlier Play chose this copy":      {found: large, at: 200 * time.Millisecond, earlier: true, want: "found", after: 700 * time.Millisecond},
		"an earlier choice and nobody answers": {earlier: true, want: "ready", after: core.PlayStartBudget},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ready := withParsed(rel("ready", cmp.Or(tc.name, "The.Signal.1999.1080p.WEB-DL.H.264-READY"), 8000))
				s := New(&lateIndexer{name: tc.found, at: tc.at}, fakeHealth{}, nil, testCfg(), Options{ProbedMedia: func(r core.Release) (core.MediaInfo, bool) {
					if r.ID != "ready" {
						return core.MediaInfo{}, false
					}
					return core.MediaInfo{Container: "mkv", Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 1920, Height: 1080}, {Type: "audio", Codec: "aac", Language: "en"}}}, true
				}})
				defer s.Close()
				ctx := core.WithIndexerPurpose(core.WithExplicitPlay(t.Context()), core.IndexerPurposePlayback)
				play := func() (string, time.Duration) {
					pressed := time.Now()
					res, err := s.RecheckPreparedAuto(ctx, core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps()}, &core.Resolution{Title: matrixTitle().Key, Release: ready, NZB: []byte("nzb:ready"), PreparedAhead: !tc.earlier})
					if err != nil {
						t.Fatal(err)
					}
					return res.Release.ID, time.Since(pressed)
				}
				if got, took := play(); got != tc.want || took != tc.after {
					t.Errorf("Play took %s after %s, want %s after %s", got, took, tc.want, tc.after)
				}
				// The second Play of the title waits for nobody, also when the search
				// has not ended or was never complete.
				if got, took := play(); tc.want == "ready" && (got != "ready" || took != 0) {
					t.Errorf("the next Play took %s after %s, want ready at once", got, took)
				}
			})
		})
	}
}
