package plex

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// Somebody presses Play on a Roku and goes back. The app's start comes after its
// stop: it is refused, and the history says that the play had stopped, not that
// the app asked for something invalid.
func TestLateStartIsNotAnInvalidRequest(t *testing.T) {
	for _, route := range []string{"start.mkv", "start.mpd"} {
		t.Run(route, func(t *testing.T) {
			f := newFixture()
			defer f.srv.Close()
			history := &watchlistPlaybackReporter{fakePlayback: f.playback}
			f.srv.setPlayback(history)
			roku := []string{"X-Plex-Product", "Plex for Roku", "X-Plex-Platform", "Roku", "X-Plex-Session-Identifier", "roku"}
			path := "/library/metadata/" + fightClub.Key.String()
			query := "?path=" + path + "&session=roku&directPlay=0&directStream=1&protocol=http"
			if rec := f.get(t, "/video/:/transcode/universal/decision"+query, roku...); rec.Code != http.StatusOK {
				t.Fatalf("decision: %d %s", rec.Code, rec.Body)
			}
			if rec := f.get(t, "/:/timeline?state=stopped&time=0&duration=1000&ratingKey="+fightClub.Key.String()+"&key="+path+"&session=roku", roku...); rec.Code != http.StatusOK {
				t.Fatalf("stop: %d %s", rec.Code, rec.Body)
			}
			history.err = nil
			rec := f.get(t, "/video/:/transcode/universal/"+route+query, roku...)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("a start after the stop: %d %s", rec.Code, rec.Body)
			}
			if !errors.Is(history.err, core.ErrPlaybackAlreadyStopped) {
				t.Errorf("the history says %v", history.err)
			}
		})
	}
}

// A start that failed for a reason of its own is told by that reason, although the
// app gets the same 400.
func TestFailedStartKeepsItsReason(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	history := &watchlistPlaybackReporter{fakePlayback: f.playback}
	f.srv.setPlayback(history)
	attempt := &playAttempt{}
	r := httptest.NewRequest(http.MethodGet, "/video/:/transcode/universal/start.mkv?path=/library/metadata/"+fightClub.Key.String()+"&session=roku", nil)
	ctx := context.WithValue(r.Context(), playAttemptKey{}, attempt)
	r = r.WithContext(context.WithValue(ctx, ctxKey{}, &Request{User: &ownerUser, ClientID: "roku", SessionID: "roku"}))
	rec := httptest.NewRecorder()
	why := errors.New("the encoder did not start")
	f.srv.writeStartErr(rec, r, FromContext(r.Context()), why)
	f.srv.reportPlayResponseFailure(r, rec.Code, rec.Header(), attempt)
	if rec.Code != http.StatusBadRequest || !errors.Is(history.err, why) {
		t.Errorf("answered %d, the history says %v", rec.Code, history.err)
	}
}
