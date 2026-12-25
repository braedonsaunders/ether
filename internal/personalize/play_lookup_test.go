package personalize

import (
	"encoding/json"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A play looks at the Homes it can have come from, not at all that were ever shown. The
// answer is the one that reading them all gives.
func TestPlayLooksOnlyAtRecentHomes(t *testing.T) {
	h := newHarness(t, nil)
	ctx := t.Context()
	s := h.e.store
	hubs := []string{"home.hiddengems", "home.top10", "home.because.42"}
	apps := []core.Protocol{"plex", "jellyfin"}
	random := rand.New(rand.NewPCG(1, 2))
	show := func(at time.Time, payload string) {
		t.Helper()
		if _, err := h.db.ExecContext(ctx, `INSERT INTO personalize_home_impressions(user_id,window_id,observed_at,payload) VALUES(7,?,?,?) ON CONFLICT DO NOTHING`,
			at.UnixNano()/int64(homeImpressionWindow), ms(at), payload); err != nil {
			t.Fatal(err)
		}
	}
	for range 150 { // over four days
		at := testNow.Add(-time.Duration(random.Int64N(int64(96 * time.Hour))))
		var shown []homeObservation
		for position, hub := range hubs {
			o := homeObservation{Day: dayOf(at, s.loc), At: ms(at) - int64(position), App: string(apps[random.IntN(2)]), Session: "s", Hub: hub, Kind: KindHiddenGems,
				Title: hub, Surface: "home", Position: position, Home: true, Recommendation: position < 2}
			for range 4 {
				o.Keys = append(o.Keys, movieKey(0, random.IntN(20)))
			}
			shown = append(shown, o)
		}
		payload, err := json.Marshal(shown)
		if err != nil {
			t.Fatal(err)
		}
		show(at, string(payload))
	}
	// As it was asked before, over everything.
	all := func(key core.RatingKey, at time.Time, app string) (hub, kind string, seen int64) {
		t.Helper()
		query := `SELECT m.hub_id,COALESCE(d.kind,''),m.observed_at FROM personalize_home_items m LEFT JOIN personalize_report_cohorts d
			ON d.day=m.day AND d.user_id=m.user_id AND d.hub_id=m.hub_id AND d.app=m.app
			WHERE m.user_id=7 AND m.item_key=? AND m.observed_at BETWEEN ? AND ? AND (?='' OR m.app=?)
			ORDER BY m.observed_at DESC,m.rank,m.hub_id,m.app,m.item_key,m.session_id LIMIT 1`
		rows, err := h.db.QueryContext(ctx, query, int64(key), ms(at.Add(-attributionWindow)), ms(at), app, app)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			if err := rows.Scan(&hub, &kind, &seen); err != nil {
				t.Fatal(err)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return hub, kind, seen
	}
	const recommended = `SELECT COUNT(*)*100000+SUM(position)+SUM(LENGTH(title)) FROM personalize_report_cohorts`
	check := func() (plays int) {
		t.Helper()
		for i := range 20 {
			for _, app := range []core.Protocol{"", "plex", "jellyfin"} {
				key, at := movieKey(0, i), testNow.Add(-time.Duration(random.Int64N(int64(40*time.Hour))))
				hub, kind, seen := all(key, at, string(app))
				got, err := s.matchRecommendation(ctx, h.db, playRecord{userID: 7, started: at}, []core.RatingKey{key}, app, 0, false)
				if err != nil || got.hub != hub || got.cohortKind != kind || got.at != seen {
					t.Fatalf("title %d for %q at %v: %+v (%v), want %s %q %d", i, app, at, got, err, hub, kind, seen)
				}
				if hub == "" {
					continue
				}
				plays++
				before := h.count(recommended)
				p := playRecord{userID: 7, key: key, tasteKey: key, started: at, updated: at}
				if err := s.insertPlay(ctx, &p, []core.RatingKey{key}, app); err != nil {
					t.Fatal(err)
				}
				if after := h.count(recommended); after != before {
					t.Fatalf("a play changed what was recommended: %d, then %d", before, after)
				}
			}
		}
		return plays
	}
	if check() == 0 {
		t.Fatal("no play came from a Home")
	}
	// Nor do the parts of Home's build look at more than they count.
	show(testNow.Add(-200*24*time.Hour), "no list")
	since := testNow.Add(-90 * 24 * time.Hour)
	shown, err := s.shownDays(ctx, 7, testNow.AddDate(0, 0, -30))
	if err != nil || len(shown) != 20 {
		t.Fatalf("%d titles shown, %v", len(shown), err)
	}
	kinds, err := s.kindShows(ctx, since)
	if days := kinds[7][KindHiddenGems]; err != nil || days < 4 {
		t.Fatalf("shown on %v days, %v", days, err)
	}
	surfaces, err := s.surfaceShows(ctx, since)
	if days := surfaces[7][surfaceKey("home", KindHiddenGems)]; err != nil || days != kinds[7][KindHiddenGems] {
		t.Fatalf("shown on Home on %v days, %v", days, err)
	}
	if _, _, err := loadExposure(ctx, h.db, since); err != nil {
		t.Fatal(err)
	}
	// A Home of last week that cannot be read is in no play's way.
	show(testNow.Add(-7*24*time.Hour), "no list")
	for i := range 20 {
		key := movieKey(0, i)
		p := playRecord{userID: 7, key: key, tasteKey: key, started: testNow, updated: testNow}
		if err := s.insertPlay(ctx, &p, []core.RatingKey{key}, "plex"); err != nil {
			t.Fatal(err)
		}
		if _, err := labelServe(ctx, h.db, 7, key, testNow.Add(-attributionWindow), testNow, p.hubID, p.id); err != nil {
			t.Fatal(err)
		}
	}
}
