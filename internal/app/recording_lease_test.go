package app

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/clusterplayback/playstate"
)

// A recording's lease is short only when a server that would claim it is there and every
// one that might keeps it that short: an older one would give a lost recording's line away.
func TestRecordingsAreShortOnlyWithoutAnOlderServer(t *testing.T) {
	a := &App{plays: playstate.New(nil, nil, "here", "boot")}
	a.plays.SetEnabled(true)
	server := func(able, draining bool) cluster.Node {
		return cluster.Node{Draining: draining, Caps: cluster.Caps{ShortRecordings: able}}
	}
	for _, tc := range []struct {
		name   string
		others []cluster.Node
		short  bool
	}{
		{"alone", nil, false},
		{"one that can", []cluster.Node{server(true, false)}, true},
		{"an older one beside it", []cluster.Node{server(true, false), server(false, false)}, false},
		{"an older one that drains", []cluster.Node{server(true, false), server(false, true)}, true},
		{"only one that drains", []cluster.Node{server(true, true)}, false},
	} {
		a.placeServers.Store(&tc.others)
		if got := a.shortRecordings(); got != tc.short {
			t.Errorf("%s: short = %v", tc.name, got)
		}
	}
}
