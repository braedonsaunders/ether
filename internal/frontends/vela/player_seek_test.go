package vela

import (
	"encoding/json"
	"fmt"
	"testing"
)

func TestPlayerSeekIsLoggedWithItsReason(t *testing.T) {
	for raw, want := range map[string]string{
		``:     "[]",
		`null`: "[]",
		`"x"`:  "[]",
		`{"reason":"timeline-hold","fromSeconds":5796.8,"toSeconds":4027.9}`:   "[seek timeline-hold seekFrom 1h36m36.8s seekTo 1h7m7.9s]",
		`{"reason":"https://host/?token=x","fromSeconds":-1,"toSeconds":1e99}`: "[seek other seekFrom 0s seekTo 720h0m0s]",
	} {
		if got := fmt.Sprint(playerSeekAttrs(json.RawMessage(raw))); got != want {
			t.Errorf("%s: %s, want %s", raw, got, want)
		}
	}
}
