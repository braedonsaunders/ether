package transcode

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func setupInfo(info *core.MediaInfo) {
	info.KeyframesSource = core.KeyframeIndexMP4STSS
	info.Keyframes = []core.KeyframePoint{{Offset: 100, SampleSize: 100}}
	info.Streams = []core.StreamInfo{{Type: "video", Codec: "h264", Width: 1920, Height: 1080, PixelFormat: "yuv420p"}}
}

// An MP4 without the decoder's setup gets a look at what is here first, then
// one fetch at most, and only while the server has time for it. The turn goes
// to the next title.
func TestAheadSetup(t *testing.T) {
	for _, tc := range []struct {
		name    string
		replies []error // to fetches
		want    int     // fetches
	}{
		{"found", []error{nil}, 1},
		{"nothing to find", []error{errors.ErrUnsupported}, 1},
		{"refused for now", []error{core.ErrNotAvailable, core.ErrNotAvailable, nil}, 3},
		{"no time", nil, 0},
		{"no pictures anyway", nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inAheadBubble(t, nil, func(t *testing.T, r *aheadRig) {
				film, other := r.source("film", 2*time.Minute), r.source("other", 2*time.Minute)
				setupInfo(&film.Info)
				if tc.name == "no pictures anyway" {
					film.Info.Streams[0].SampleAspectRatio = "4:3"
				}
				var asked []string
				fetches := 0
				r.thumbs.ahead.Setup = func(_ context.Context, _ string, fetch bool) (int, error) {
					if !fetch {
						asked = append(asked, "look")
						return 0, core.ErrNotAvailable
					}
					asked = append(asked, "setup")
					err := tc.replies[fetches]
					fetches++
					return 0, err
				}
				r.thumbs.ahead.Fetch = func(_ context.Context, input string, at time.Duration) (int, error) {
					if input == film.InputURL {
						t.Error("fetched a picture without the setup")
					}
					asked = append(asked, "picture")
					r.arrive(int(at / time.Second))
					return 1, nil
				}
				r.set(func() { r.refused = tc.name == "no time" })
				r.report(film, 0)
				r.report(other, 0)
				time.Sleep(3 * time.Minute)
				synctest.Wait()
				if fetches != tc.want {
					t.Errorf("%d fetches for the setup, want %d", fetches, tc.want)
				}
				if tc.want == 0 {
					if slices.Contains(asked, "look") || slices.Contains(asked, "setup") {
						t.Errorf("asked %v", asked)
					}
					return
				}
				first := asked[0]
				asked = slices.DeleteFunc(asked, func(what string) bool { return what == "look" })
				if first != "look" || len(asked) < 2 || asked[0] != "setup" || asked[1] != "picture" {
					t.Errorf("%s, then %v", first, asked)
				}
			})
		})
	}
}

// Two people watch one title. Each play has its own try, and a play whose file
// turned out to be of no use isn't asked again with every report.
func TestAheadSetupIsPerPlay(t *testing.T) {
	inAheadBubble(t, nil, func(t *testing.T, r *aheadRig) {
		film := r.source("film", 2*time.Minute)
		setupInfo(&film.Info)
		second := film
		second.InputURL += "-second"
		looks, fetches := map[string]int{}, map[string]int{}
		useless := false
		r.thumbs.ahead.Setup = func(_ context.Context, input string, fetch bool) (int, error) {
			if fetch {
				fetches[input]++
				return 1, core.ErrSourceUnavailable
			}
			looks[input]++
			if useless {
				return 0, errors.ErrUnsupported
			}
			return 0, core.ErrNotAvailable
		}
		r.thumbs.ahead.Fetch = func(context.Context, string, time.Duration) (int, error) { return 0, core.ErrNotAvailable }
		for _, src := range []core.TrickplaySource{film, second, film, second} {
			for i := range 6 {
				r.report(src, time.Duration(i)*10*time.Second)
				time.Sleep(10 * time.Second)
			}
		}
		synctest.Wait()
		if fetches[film.InputURL] != 1 || fetches[second.InputURL] != 1 {
			t.Errorf("fetches %v, want one for each play", fetches)
		}
		if looks[film.InputURL] < 6 {
			t.Errorf("%d looks at what is here after the fetch failed", looks[film.InputURL])
		}
		useless = true
		clear(looks)
		for i := range 10 {
			r.report(film, time.Duration(i)*10*time.Second)
			time.Sleep(10 * time.Second)
		}
		synctest.Wait()
		if looks[film.InputURL] != 1 {
			t.Errorf("%d looks at a file of no use", looks[film.InputURL])
		}
	})
}

// Nobody knows which of several videos the index belongs to, and what can't
// have pictures for another reason needs no setup.
func TestLacksPreviewSetup(t *testing.T) {
	for name, tc := range map[string]struct {
		change      func(*core.MediaInfo)
		lacks, made bool
	}{
		"saved":      {func(*core.MediaInfo) {}, true, false},
		"complete":   {func(i *core.MediaInfo) { i.Streams[0].PreviewDecoderConfig = "known" }, false, true},
		"two videos": {func(i *core.MediaInfo) { i.Streams = append(i.Streams, i.Streams[0]) }, false, false},
		"two videos, complete": {func(i *core.MediaInfo) {
			i.Streams[0].PreviewDecoderConfig = "known"
			i.Streams = append(i.Streams, i.Streams[0])
		}, false, false},
		"with sound":                 {func(i *core.MediaInfo) { i.Streams = append(i.Streams, core.StreamInfo{Type: "audio"}) }, true, false},
		"AV1":                        {func(i *core.MediaInfo) { i.Streams[0].Codec = "av1" }, false, false},
		"parameters in the pictures": {func(i *core.MediaInfo) { i.Streams[0].CodecTag = "avc3" }, false, false},
		"hev1":                       {func(i *core.MediaInfo) { i.Streams[0].Codec, i.Streams[0].CodecTag = "hevc", "hev1" }, false, false},
		"hvc1":                       {func(i *core.MediaInfo) { i.Streams[0].Codec, i.Streams[0].CodecTag = "hevc", "hvc1" }, true, false},
		"no sizes":                   {func(i *core.MediaInfo) { i.Keyframes[0].SampleSize = 0 }, false, false},
	} {
		var info core.MediaInfo
		setupInfo(&info)
		tc.change(&info)
		if n := testing.AllocsPerRun(10, func() { LacksPreviewSetup(info) }); n != 0 {
			t.Errorf("%s: %v allocations for a question", name, n)
		}
		if lacks, made := LacksPreviewSetup(info), indexedPreviewVideo(info) != nil; lacks != tc.lacks || made != tc.made {
			t.Errorf("%s: lacks %v, made %v", name, lacks, made)
		}
	}
}
