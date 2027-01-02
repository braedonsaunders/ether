package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/testutil/perfbudget"
)

// homeCachedStatements bounds a Home served from its cache. The cache still
// checks the viewer, the policy and the listing revisions.
const homeCachedStatements = 30

// homeAdmissionReads bounds Local folders admission reads for one screen:
// a few per library scope, never one per card.
const homeAdmissionReads = 16

// TestHomeDuringUpgradeIsConstantAndCached opens a beta 7 library at two
// sizes as a server does, so the upgrade work that follows the size of the
// data is still pending, and reads every client's Home before any of it
// runs. No recommendation model is built beforehand either.
//
//   - A cold Home reads the same number of statements and about the same
//     number of rows at both sizes: nothing is read per title or per hub.
//   - Local folders admission is read once per set of cards, not per card.
//   - Once the work the first read started has finished, repeats are served
//     from the cache, also when that Home is partial because some of its
//     inputs are still pending.
func TestHomeDuringUpgradeIsConstantAndCached(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a beta 7 library ten times the base size")
	}
	// What a page waits for can get ready while it is read, whenever this machine finds the
	// time for it, and the page is built again then. Such a read says nothing about one
	// build. So each of Plex's pages and Vela's is read twice, under two names, and where the first read
	// was not a single build at either size, the second ones are compared.
	type measured struct{ cold, again homeUpgradeRead }
	alone := func(read func() homeUpgradeRead) (homeUpgradeRead, bool) {
		epoch := core.HomeWorkEpoch()
		r := read()
		return r, core.HomeWorkEpoch() == epoch
	}
	type routeKey struct{ name, path string }
	sizes := []int{1, 10}
	byScale := map[int]map[routeKey]measured{}
	measure := func(t *testing.T, scale int) {
		// Hold the clock still. A tick between routes costs a boundary probe, and
		// a new minute reads titles again that the catalogue had kept, at either
		// size.
		now := time.Now()
		f := newHomeUpgradeFixture(t, scale, homeUpgradeFixtureOptions{counts: homeUpgradeCounts, now: func() time.Time { return now }})
		ctx := context.Background()
		var titles int
		if err := f.a.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_titles WHERE type IN ('movie','show')`).Scan(&titles); err != nil || titles != scale*(homeUpgradeCounts.movies+homeUpgradeCounts.shows) {
			t.Fatalf("size %d: unexpected catalogue size %d: %v", scale, titles, err)
		}
		if !store.OnlineUpgrade(ctx, f.a.db).Pending() {
			t.Fatalf("size %d: the upgrade left nothing pending; the fixture no longer exercises it", scale)
		}
		// The first page of all starts the work its rows wait for.
		for _, route := range f.routes {
			if route.name == "plex" && route.path == "/hubs/promoted" {
				route.path += "?first=1"
				f.read(t, route)
			}
		}
		byScale[scale] = map[routeKey]measured{}
		for _, route := range f.routes {
			capture := isPlexHome(route.name, route.path)
			read := func(route homeUpgradeRoute) homeUpgradeRead {
				if capture {
					store.CaptureCallSites(true)
					defer store.CaptureCallSites(false)
				}
				return f.read(t, route)
			}
			cold, single := alone(func() homeUpgradeRead { return read(route) })
			var again homeUpgradeRead
			if strings.HasPrefix(route.name, "plex") || route.name == "vela" {
				for n := range 50 {
					other, sep := route, "?"
					if strings.Contains(route.path, "?") {
						sep = "&"
					}
					other.path += fmt.Sprintf("%sagain=%d", sep, n)
					r, one := alone(func() homeUpgradeRead { return read(other) })
					if one {
						again = r
						break
					}
					t.Logf("size %d %s %s: something got ready while it was read again", scale, route.name, route.path)
				}
				if again.code == 0 {
					t.Fatalf("size %d %s %s: no read without something getting ready beside it", scale, route.name, route.path)
				}
				if !single {
					t.Logf("size %d %s %s: something got ready while it was read first: %d statements", scale, route.name, route.path, cold.stmts)
					cold.stmts = -1
				}
			}
			// The first read can start a library pool or model build whose
			// publication is an event a partial Home is rebuilt on. Allow
			// for those; a Home rebuilt on every read never settles.
			var reads []int64
			stable := false
			var previous homeUpgradeRead
			legacyViews := route.name == jellyfinLegacyViews
			var previousViews []upgradeHomeView
			if legacyViews {
				if cold.cacheHit {
					t.Fatal("legacy Jellyfin Views reported a response cache hit")
				}
				previousViews = upgradeHomeViewList(t, cold)
			}
			for range 8 {
				if strings.HasPrefix(route.name, "plex") {
					// A Home that lacks a row goes out, and a whole one is built behind it.
					// That takes as long as the machine needs. Only then the next one is
					// read: it has to come from memory.
					awaitPlexHomes(t, f.a)
				}
				r := f.read(t, route)
				reads = append(reads, r.stmts)
				if legacyViews {
					if r.cacheHit {
						t.Fatal("legacy Jellyfin Views reported a response cache hit")
					}
					views := upgradeHomeViewList(t, r)
					if slices.Equal(previousViews, views) {
						stable = true
						break
					}
					previousViews = views
					continue
				}
				if previous.cacheHit && r.cacheHit && previous.partial == r.partial && bytes.Equal(previous.body, r.body) {
					stable = true
					if warm := max(previous.stmts, r.stmts); warm > homeCachedStatements {
						perfbudget.Exceeded(t, "size %d %s %s: cached Home used %d statements, want at most %d",
							scale, route.name, route.path, warm, homeCachedStatements)
					}
					break
				}
				previous = r
			}
			t.Logf("size %d %s %s: cold %d statements %d rows (%d admission), then %v",
				scale, route.name, route.path, cold.stmts, cold.rows, localAdmissionReads(cold.statements), reads)
			if legacyViews && !stable {
				t.Errorf("size %d %s %s did not settle on a stable view list", scale, route.name, route.path)
			} else if !stable {
				t.Errorf("size %d %s %s did not serve two consecutive cached reads of the same Home snapshot: %d statements cold, then %v",
					scale, route.name, route.path, cold.stmts, reads)
			}
			byScale[scale][routeKey{route.name, route.path}] = measured{cold: cold, again: again}
		}
		if !store.OnlineUpgrade(ctx, f.a.db).Pending() {
			t.Fatalf("size %d: the upgrade finished while Home was read; the reads were not measured mid-upgrade", scale)
		}
	}
	for _, scale := range sizes {
		if !t.Run(fmt.Sprintf("%dx", scale), func(t *testing.T) { measure(t, scale) }) {
			return
		}
	}
	small, large := byScale[sizes[0]], byScale[sizes[1]]
	for route := range small {
		type sized struct {
			cold      homeUpgradeRead
			admission int64
		}
		of := func(m measured) sized {
			r := m.cold
			if small[route].cold.stmts < 0 || large[route].cold.stmts < 0 {
				r = m.again
			}
			return sized{r, localAdmissionReads(r.statements)}
		}
		s, l := of(small[route]), of(large[route])
		label := route.name + " " + route.path
		// Where reading the first cards takes long, which is so on a busy machine as well, a page
		// of Plex goes out with the rows that are shown and is made whole behind the answer. That
		// is one build after the other, and at most twice what one reads.
		builds := int64(1)
		if l.cold.partial && !s.cold.partial && strings.HasPrefix(route.name, "plex") {
			builds = 2
		}
		// A few statements move with the data (three reads of facts have one part more);
		// work per title or per hub moves by hundreds.
		if l.cold.stmts > builds*s.cold.stmts+6 {
			perfbudget.Exceeded(t, "%s: cold Home grew with the library: %d statements at 1×, %d at 10×", label, s.cold.stmts, l.cold.stmts)
			if isPlexHome(route.name, route.path) {
				logColdPlexHubsDifference(t, s.cold, l.cold)
			}
		}
		if l.cold.rows > builds*s.cold.rows+s.cold.rows/5+50 {
			perfbudget.Exceeded(t, "%s: cold Home rows grew with the library: %d at 1×, %d at 10×", label, s.cold.rows, l.cold.rows)
		}
		if s.admission > homeAdmissionReads || l.admission > builds*homeAdmissionReads {
			perfbudget.Exceeded(t, "%s: Local folders admission used %d statements at 1× and %d at 10×, want at most %d", label, s.admission, l.admission, builds*homeAdmissionReads)
		}
		if l.admission > builds*s.admission {
			perfbudget.Exceeded(t, "%s: Local folders admission grew with the library: %d statements at 1×, %d at 10×", label, s.admission, l.admission)
		}
	}
}

// isPlexHome reports a page whose statements are named when it reads more than it may.
func isPlexHome(name, path string) bool {
	return strings.HasPrefix(name, "plex") && strings.HasPrefix(path, "/hubs")
}

type upgradeHomeView struct{ ID, Name string }

// awaitPlexHomes waits until Plex builds nothing behind its answers any more.
func awaitPlexHomes(t *testing.T, a *App) {
	t.Helper()
	inst, ok := a.frontends.registry.Instance("plex")
	if !ok {
		t.Fatal("Plex isn't mounted")
	}
	worker := inst.(interface{ BackgroundSignals() []<-chan struct{} })
	hangs := time.After(10 * time.Minute)
	for busy := true; busy; {
		busy = false
		for _, signal := range worker.BackgroundSignals() {
			if signal == nil {
				continue
			}
			busy = true
			select {
			case <-signal:
			case <-hangs:
				t.Fatal("what Plex builds behind its answers never ends")
			}
		}
	}
}

func upgradeHomeViewList(t *testing.T, response homeUpgradeRead) []upgradeHomeView {
	t.Helper()
	var result struct{ Items []upgradeHomeView }
	if err := json.Unmarshal(response.body, &result); err != nil || len(result.Items) == 0 {
		t.Fatalf("Jellyfin Views did not return a nonempty view list: %v", err)
	}
	for _, view := range result.Items {
		if view.ID == "" || view.Name == "" {
			t.Fatalf("Jellyfin Views returned a view without ID or name: %+v", view)
		}
	}
	return result.Items
}

func logColdPlexHubsDifference(t *testing.T, small, large homeUpgradeRead) {
	t.Helper()
	t.Logf("/hubs cold responses: 1× partial=%t, 10× partial=%t", small.partial, large.partial)

	type work struct{ calls, rows int64 }
	bySource := map[string][2]work{}
	for i, read := range [2]homeUpgradeRead{small, large} {
		for _, statement := range read.statements {
			// Keep the first source frame and strip any machine-specific path.
			frame, _, _ := strings.Cut(statement.Site, " < ")
			frame = strings.ReplaceAll(frame, `\`, "/")
			source := "(unknown source)"
			if frame != "" {
				if relative, ok := strings.CutPrefix(frame, "internal/"); ok {
					source = "internal/" + relative
				} else if _, relative, ok := strings.Cut(frame, "/internal/"); ok {
					source = "internal/" + relative
				} else {
					source = path.Base(frame)
				}
			}
			pair := bySource[source]
			pair[i].calls += statement.Count
			pair[i].rows += statement.Rows
			bySource[source] = pair
		}
	}
	for _, source := range slices.Sorted(maps.Keys(bySource)) {
		pair := bySource[source]
		if pair[0] != pair[1] {
			t.Logf("/hubs cold %s: 1× %d calls %d rows, 10× %d calls %d rows", source, pair[0].calls, pair[0].rows, pair[1].calls, pair[1].rows)
		}
	}
}
