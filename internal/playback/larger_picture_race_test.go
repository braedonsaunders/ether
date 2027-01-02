package playback

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Beyond the usual list a race opens copies of any size one after the other. One with a
// larger picture that is about to open does not lose to a smaller one by a moment, and
// one that only hangs keeps nobody waiting.
func TestTheLargerPictureIsWaitedForByAMoment(t *testing.T) {
	const (
		never     = time.Hour
		firstByte = 250 * time.Millisecond // before it is open
	)
	for _, tc := range []struct {
		name         string
		large, small time.Duration
		plays        string
		notAfter     time.Duration
	}{
		{"it opens a moment later", 800 * time.Millisecond, 100 * time.Millisecond, "large", 900 * time.Millisecond},
		{"it opens first", 200 * time.Millisecond, 100 * time.Millisecond, "large", 300 * time.Millisecond},
		{"it hangs", never, 100 * time.Millisecond, "small", 700 * time.Millisecond},
		{"it has hung for a while", never, 700 * time.Millisecond, "small", 1300 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newBubbleHarness(t, []*fakeRelease{mkv("large", 40<<20, time.Minute), mkv("small", 20<<20, time.Minute)}, nil)
				h.m.deps.FetchNZB = func(_ context.Context, r core.Release) ([]byte, error) { return []byte("nzb-" + r.ID), nil }
				h.m.deps.NativeProbe = func(ctx context.Context, src core.MediaSource) (*core.MediaInfo, error) {
					takes := map[string]time.Duration{"large": tc.large, "small": tc.small}[src.ReleaseID()]
					select {
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-time.After(max(0, takes-firstByte)):
						core.SourceProgressFrom(ctx).Received(1000)
						time.Sleep(min(takes, firstByte))
						return &core.MediaInfo{Container: "mkv", Size: 20 << 20, Duration: time.Minute, Streams: []core.StreamInfo{{Type: "video", Codec: "h264"}, {Index: 1, Type: "audio", Codec: "aac"}}}, nil
					}
				}
				alternates := []core.Release{
					{ID: "large", Name: "large", Protocol: core.ProtocolUsenet, Info: core.ReleaseInfo{Height: 2160}},
					{ID: "small", Name: "small", Protocol: core.ProtocolUsenet, Info: core.ReleaseInfo{Height: 1080}},
				}
				ctx, cancel := h.m.startupContext(core.WithExplicitPlay(t.Context()), defaultCaps("tv"), true)
				defer cancel()
				ctx = context.WithValue(ctx, afterSilenceKey{}, true)
				s := preferenceSession(h)
				s.user, s.sources = *owner, newSourceLifetime(owner.ID, "", "tv")
				guess := func(size int64) core.MediaInfo { return core.MediaInfo{Size: size, Duration: time.Minute} }
				pressed := time.Now()
				out := h.m.raceInitialAlternates(ctx, s, core.QualityProfile{}, nil, nil, alternates, guess, 1, 0)
				took := time.Since(pressed)
				if out.g == nil {
					t.Fatalf("nothing opened after %s: %v", took, out.lastErr)
				}
				defer h.m.dropGeneration(out.g)
				if got := out.g.releaseID(); got != tc.plays || took > tc.notAfter {
					t.Fatalf("plays %s after %s, want %s within %s", got, took, tc.plays, tc.notAfter)
				}
			})
		})
	}
}
