package plex

import (
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A daily watch time or episodes-in-a-row refusal reaches a Plex app as
// the decision's text, and a limit stop reaches it as the termination
// reason on the stream's next timeline (Plex apps show no other message).
func TestWatchLimitRefusalAndStopReachPlex(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	const refusal = "Watch time is used up for today. You can watch again tomorrow."
	f.playback.failures[fightClub.Key] = &core.ErrBedtime{NextAllowedAt: fixedNow.Add(time.Hour), Limit: core.TimeLimitDailyWatch, Message: refusal}
	rec := f.get(t, "/video/:/transcode/universal/decision?path=/library/metadata/1000000000000550&session=limit-d", jsonAccept...)
	if !strings.Contains(rec.Body.String(), refusal) {
		t.Fatalf("decision %d did not carry the limit text: %s", rec.Code, rec.Body.String())
	}
	delete(f.playback.failures, fightClub.Key)

	f.get(t, "/:/timeline?ratingKey=1000000000000550&state=playing&time=1000&duration=10000", "X-Plex-Session-Identifier", "limit-s", "X-Plex-Token", friendToken)
	f.srv.NoteOwnerStop("limit-s", "Time for dinner")
	rec = f.get(t, "/:/timeline?ratingKey=1000000000000550&state=playing&time=2000&duration=10000", "X-Plex-Session-Identifier", "limit-s", "X-Plex-Token", friendToken)
	if !strings.Contains(rec.Body.String(), `terminationText="Time for dinner"`) {
		t.Fatalf("termination: %s", rec.Body.String())
	}
}
