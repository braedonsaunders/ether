package transcode

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// unevenKeyframes is an index no time-based plan would reproduce by accident.
func unevenKeyframes(n int) []core.KeyframePoint {
	points := make([]core.KeyframePoint, n)
	for i := range points {
		at := time.Duration(i)*500*time.Millisecond + time.Duration(i%7)*37*time.Millisecond
		points[i] = core.KeyframePoint{Time: at, Offset: int64(i) * 4096}
	}
	return points
}

func TestConvertedVideoPlansTheSameWithoutTheIndex(t *testing.T) {
	plan := func(keys []core.KeyframePoint) (string, string) {
		fr := newFakeRunner()
		m := newTestManager(t, fr, config.Transcode{ABRLadder: true})
		req := ladderEncodeRequest(t, "plan", 10*time.Minute)
		req.Info.Keyframes = keys
		s := startSession(t, m, req)
		rec := httptest.NewRecorder()
		s.ServePlaylist(rec, httptest.NewRequest(http.MethodGet, "/index.m3u8", nil))
		if r := get(t, s, 3); r.Code != 200 {
			t.Fatalf("segment 3: %d", r.Code)
		}
		// Each session has its own media generation and temporary directory.
		scrub := regexp.MustCompile(`g-[0-9a-f]{32}|\S*[/\\]Test\S*`)
		args := strings.Join(fr.lastStart(), " ")
		return scrub.ReplaceAllString(rec.Body.String(), "X"), scrub.ReplaceAllString(args, "X")
	}
	playlist, args := plan(unevenKeyframes(1200))
	barePlaylist, bareArgs := plan(nil)
	if playlist != barePlaylist {
		t.Errorf("playlist differs without the index:\n%s\n---\n%s", playlist, barePlaylist)
	}
	if args != bareArgs {
		t.Errorf("ffmpeg arguments differ without the index:\n%s\n%s", args, bareArgs)
	}
}

func TestWithoutUnusedKeyframesKeepsTheCallersIndex(t *testing.T) {
	converted := core.HLSRequest{
		Info:     core.MediaInfo{Streams: []core.StreamInfo{{Type: "video", Codec: "hevc"}}, Keyframes: unevenKeyframes(1025)},
		Decision: core.Decision{Kind: core.DecisionTranscode},
	}
	if got := WithoutUnusedKeyframes(converted); len(got.Info.Keyframes) != 0 {
		t.Fatalf("converted video kept %d keyframes", len(got.Info.Keyframes))
	}
	if len(converted.Info.Keyframes) != 1025 {
		t.Fatalf("caller's index changed: %d", len(converted.Info.Keyframes))
	}
	copied := converted
	copied.Decision.VideoCopy = true
	if got := WithoutUnusedKeyframes(copied); len(got.Info.Keyframes) != 1025 {
		t.Fatalf("copied video lost the index: %d", len(got.Info.Keyframes))
	}
	ladder := converted
	ladder.QualityVariants = []core.QualityVariant{{Decision: core.Decision{VideoCopy: true}}}
	if got := WithoutUnusedKeyframes(ladder); len(got.Info.Keyframes) != 1025 {
		t.Fatalf("a copied quality variant lost the index: %d", len(got.Info.Keyframes))
	}
}
