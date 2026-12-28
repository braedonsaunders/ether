package service

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// An app that writes an event's time in the zone of the device gets a poster without
// it, under an address of its own: the one with the time may be in the app's cache.
func TestEventPosterWithoutTheTime(t *testing.T) {
	event := &core.Title{Key: core.EventKey("a:b:1"), Type: core.TypeMovie, Title: "East vs West",
		Event: &core.TitleEvent{League: "beta", Short: "BET", Label: "BET · Dec 22 7:30 PM"}}
	var stamps []string
	for untimed, want := range map[bool]string{false: "BET · Dec 22 7:30 PM", true: "BET"} {
		source := (Source{Generated: stubGeneratedPoster{}}).WithHostPolicy(core.FrontendHostPolicy{UntimedEventPosters: untimed}).(*Source)
		poster, ok := source.generatedPoster(context.Background(), event, nil, frontend.ImagePoster)
		if !ok || poster.Subtitle != want || poster.Title != event.Title {
			t.Errorf("without the time %t: %+v, %t", untimed, poster, ok)
		}
		stamps = append(stamps, poster.Stamp())
	}
	if stamps[0] == stamps[1] {
		t.Error("both posters have the same address")
	}
	if event.Event.Label != "BET · Dec 22 7:30 PM" {
		t.Error("the shared title was changed")
	}
}
