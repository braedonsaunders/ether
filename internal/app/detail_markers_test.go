package app

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/markers"
	"github.com/braedonsaunders/ether/internal/store"
)

type markerRequests chan struct{}

func (m markerRequests) RoundTrip(r *http.Request) (*http.Response, error) {
	m <- struct{}{}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Request: r, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
}

// An opened title page asks for the skip markers as soon as it knows its
// file, so Play finds them stored.
func TestTitlePageFetchesSkipMarkers(t *testing.T) {
	db := store.OpenTest(t)
	asked := make(markerRequests, 1)
	svc := markers.New(markers.Options{DB: db, Enabled: true, HTTPClient: &http.Client{Transport: asked}})
	defer svc.Close()
	a := &App{markers: svc}
	a.prepareDetailTracks(&core.Title{Key: core.MovieKey(42), Type: core.TypeMovie}, &core.User{ID: 1}, core.ClientCaps{}, core.Release{}, core.MediaInfo{Duration: time.Hour})
	<-asked
}

// The next episode begins by itself, without a page. Its markers are asked for while the
// one before it plays, and are stored for its start.
func TestNextEpisodeHasItsSkipMarkersBeforeItBegins(t *testing.T) {
	db := store.OpenTest(t)
	asked := make(markerRequests, 1)
	svc := markers.New(markers.Options{DB: db, Enabled: true, HTTPClient: &http.Client{Transport: asked}})
	defer svc.Close()
	a := &App{markers: svc}
	next, info := core.EpisodeKey(1396, 4, 2), core.MediaInfo{Duration: 50 * time.Minute}
	a.fetchNextMarkers(next, info)
	<-asked
	<-svc.WarmForViewer(next, info) // joins the one under way
	if _, err := svc.PlaybackMarkers(t.Context(), next, info); err != nil || len(asked) != 0 {
		t.Fatalf("asked again at the start: %d, %v", len(asked), err)
	}
}

// heldMarkers answers when it is told to.
type heldMarkers struct {
	asked  chan struct{}
	answer chan struct{}
}

func (m heldMarkers) RoundTrip(r *http.Request) (*http.Response, error) {
	m.asked <- struct{}{}
	select {
	case <-m.answer:
	case <-r.Context().Done():
		return nil, r.Context().Err()
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Request: r,
		Body: io.NopCloser(strings.NewReader(`{"intro":[{"start_ms":60000,"end_ms":120000}]}`))}, nil
}

// A Play asks for the skip markers with its file, before the first answer that names
// them is written. That answer has them if they came in between, and waits no longer
// than before if not. The page, the Play and the answer share one request.
func TestPlayAsksForSkipMarkersWithItsFile(t *testing.T) {
	title := &core.Title{Key: core.EpisodeKey(42, 1, 2), Type: core.TypeEpisode}
	info := core.MediaInfo{Duration: time.Hour}
	for name, page := range map[string]bool{"straight from a card": false, "from its page": true} {
		for came, answered := range map[string]bool{"in time": true, "too late": false} {
			t.Run(name+", "+came, func(t *testing.T) {
				held := heldMarkers{asked: make(chan struct{}, 4), answer: make(chan struct{})}
				svc := markers.New(markers.Options{DB: store.OpenTest(t), Enabled: true, HTTPClient: &http.Client{Transport: held}})
				defer svc.Close()
				a := &App{markers: svc}
				if page {
					a.prepareDetailTracks(title, &core.User{ID: 1}, core.ClientCaps{}, core.Release{}, info)
				}
				a.beginPlayTracks(title, &core.User{ID: 1}, core.ClientCaps{}, core.Release{}, info)
				<-held.asked // nobody has asked for the markers yet
				want := 0
				if answered {
					want = 1
					close(held.answer)
					<-svc.WarmForViewer(title.Key, info)
				}
				got, err := svc.PlaybackMarkers(t.Context(), title.Key, info)
				if err != nil || len(got) != want {
					t.Errorf("the first answer has %+v, %v, want %d", got, err, want)
				}
				if n := len(held.asked); n != 0 {
					t.Errorf("%d more requests for one file", n)
				}
			})
		}
	}
}
