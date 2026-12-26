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
