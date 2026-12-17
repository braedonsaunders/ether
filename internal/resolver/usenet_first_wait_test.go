package resolver

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestUsenetFirstWaitOverdueFallbackCountsFromFirstPass(t *testing.T) {
	cases := []struct {
		name     string
		fallback bool
		started  time.Duration
		first    time.Duration
		want     bool
	}{
		{"fallback, old start, rows had the window", true, 6 * time.Second, 600 * time.Millisecond, true},
		{"fallback, old start, first row just arrived", true, 6 * time.Second, 100 * time.Millisecond, false},
		{"first pass unchanged", false, 6 * time.Second, 600 * time.Millisecond, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := testCfg()
			s := New(nil, nil, nil, cfg, Options{})
			t.Cleanup(func() { _ = s.Close() })
			route := &usenetRouting{fallback: c.fallback, started: time.Now().Add(-c.started)}
			ctx := context.WithValue(t.Context(), usenetRoutingKey{}, route)
			title := matrixTitle()
			prep := newSearchPreparation(ctx, s, core.ResolveRequest{Title: title}, searchRequestFor(title), core.QualityProfile{}, "", false)
			t.Cleanup(prep.close)
			prep.arrived([]core.Release{rel("a", "The.Signal.1999.1080p.BluRay.x264-GROUP", 6000)})
			prep.first = time.Now().Add(-c.first)
			got := prep.overdueResults(ctx)
			if (len(got) == 1) != c.want {
				t.Fatalf("overdueResults = %v, want slate %v", got, c.want)
			}
		})
	}
}

func TestUsenetFirstWaitFallbackCanStartOnRows(t *testing.T) {
	torrent := rel("t", "The.Signal.1999.1080p.BluRay.x264-GROUP", 6000)
	torrent.Protocol = core.ProtocolTorrent
	usenet := rel("u", "The.Signal.1999.1080p.BluRay.x264-OTHER", 6000)
	usenet.Protocol = core.ProtocolUsenet
	placeholder := torrent
	placeholder.Name = "No results!"
	cases := []struct {
		name  string
		route *usenetRouting
		rows  []core.Release
		want  bool
	}{
		{"first pass with a torrent row", &usenetRouting{}, []core.Release{usenet, torrent}, true},
		{"fallback pass", &usenetRouting{fallback: true}, []core.Release{torrent}, false},
		{"always Usenet", &usenetRouting{only: true}, []core.Release{torrent}, false},
		{"cooloff", &usenetRouting{cooloff: true}, []core.Release{torrent}, false},
		{"nil route", nil, []core.Release{torrent}, false},
		{"only Usenet rows", &usenetRouting{}, []core.Release{usenet}, false},
		{"only a placeholder row", &usenetRouting{}, []core.Release{placeholder}, false},
		{"no rows", &usenetRouting{}, nil, false},
	}
	for _, c := range cases {
		if got := fallbackCanStartOnRows(c.route, c.rows); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}
