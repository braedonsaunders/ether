package newznab

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// An answer that is no whole NZB says nothing of the post: the release rests for
// minutes, longer each time, also after a restart, and is taken as soon as the
// indexer hands it over.
func TestOddAnswerRestsTheRelease(t *testing.T) {
	cut := playableNZB[:strings.Index(playableNZB, "</segments>")]
	for name, answer := range map[string]string{
		"empty": "", "a page": "<html>busy</html>", "cut off": cut, "no parts": "<nzb></nzb>",
	} {
		t.Run(name, func(t *testing.T) {
			h := newGrabHouse(t, "sqlite")
			h.serve(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, answer) })
			lib := h.vault()
			c := h.client(Options{Vault: lib})
			rel := core.Release{ID: "r1", GUID: "g1", IndexerID: h.cfg.ID, Name: "Movie.2020.1080p", NZBURL: h.cfg.URL + "/get/1"}

			last := time.Duration(0)
			for try := 1; try <= 12; try++ {
				_, err := c.FetchNZB(t.Context(), rel)
				var rest *GrabRefusal
				if !errors.As(err, &rest) {
					t.Fatalf("answer %d: no rest: %v", try, err)
				}
				pause := rest.RetryAt.Sub(h.now())
				if try == 1 && pause > 5*time.Minute || pause < last || pause > 12*time.Hour {
					t.Fatalf("answer %d: rests %v after %v", try, pause, last)
				}
				if _, err := c.FetchNZB(t.Context(), rel); !errors.As(err, &rest) || h.requests.Load() != int64(try) {
					t.Fatalf("asked again while it rests: %d requests, %v", h.requests.Load(), err)
				}
				if try == 2 { // a restart
					if _, err := h.client(Options{Vault: lib}).FetchNZB(t.Context(), rel); !errors.As(err, &rest) || h.requests.Load() != int64(try) {
						t.Fatalf("asked again after a restart: %d requests, %v", h.requests.Load(), err)
					}
				}
				last = pause
				h.pass(pause + time.Second)
			}
			h.serve(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, playableNZB) })
			if body, err := c.FetchNZB(t.Context(), rel); err != nil || string(body) != playableNZB {
				t.Fatalf("the whole file: %d bytes, %v", len(body), err)
			}
		})
	}
}

// What the indexer says of the release itself is no odd answer.
func TestNoSuchItemIsNoOddAnswer(t *testing.T) {
	h := newGrabHouse(t, "sqlite")
	h.serve(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `<error code="300" description="No such item"/>`)
	})
	_, err := h.client(Options{Vault: h.vault()}).FetchNZB(t.Context(), core.Release{ID: "r1", GUID: "g1", IndexerID: h.cfg.ID, NZBURL: h.cfg.URL + "/get/1"})
	var api *APIError
	var rest *GrabRefusal
	if !errors.As(err, &api) || errors.As(err, &rest) {
		t.Fatalf("got %v", err)
	}
}
