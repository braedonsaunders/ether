package plex

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// Auto chosen in the player after a hand pick is the viewer asking Ether to
// choose: it chooses anew and the film goes on. A later Resume with nothing
// chosen still keeps the hand pick.
func TestPlexAutoChosenInThePlayerAfterAHandPickChoosesAnew(t *testing.T) {
	const best, picked = "rel-remux", "rel-1080"
	for _, tc := range []struct {
		name   string
		resume bool // from the title page after the viewer left the player
		want   string
	}{
		{name: "Auto in the player", want: best},
		{name: "Resume after leaving", resume: true, want: picked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newPlayedLab(t, 0, playedLowBitrate)
			name := "Fjord.Harbor.1999.1080p.BluRay.REMUX.AVC.DTS-HD.MA.5.1-GRP"
			releases := append([]core.Release{{ID: best, GUID: best, Indexer: "offline", Name: name, Size: 30 << 30,
				PubDate: fixedNow.Add(-24 * time.Hour), NZBURL: "offline", Info: releaseparse.Parse(name)}}, x.idx.releases...)
			x.engine.sizes = map[string]int64{best: 30 << 30}
			// Time passes for the player too: a switch comes well after the start.
			x.plexAges = true
			x.restart(t)
			x.setSearch(t, true, releases)

			// The first answer can come before the search has finished and then lists
			// Auto alone. The app reads the page again once the versions are known.
			x.detailSubs(t, playedLAN)
			if searched := x.rs.RefillSearchCache(&x.title); searched != nil {
				<-searched
			}
			x.detailSubs(t, playedLAN)
			live := func(query url.Values, session string) string {
				t.Helper()
				rec := x.request(t, x.decisionPath(query), playedLAN, "X-Plex-Session-Identifier", session)
				if rec.Code != http.StatusOK {
					t.Fatalf("decision %d: %s", rec.Code, rec.Body.String())
				}
				pr := &Request{User: &ownerUser, ClientID: playedAndroid["X-Plex-Client-Identifier"], SessionID: session}
				_, playID := x.f.srv.playIDs.admitted(x.f.srv.playIdentityFor(pr, x.title.Key))
				ps, ok := x.mgr.Session(playID)
				if !ok {
					t.Fatalf("decision admitted nothing: %s", rec.Body.String())
				}
				return ps.Resolution.Release.ID
			}
			var mediaIndex string
			for i := 1; i < 8 && mediaIndex == ""; i++ {
				if got := live(url.Values{"mediaIndex": {fmt.Sprint(i)}, "session": {"first"}}, "first"); got == picked {
					mediaIndex = fmt.Sprint(i)
				}
			}
			if mediaIndex == "" {
				t.Fatalf("no listed version plays %s", picked)
			}
			t.Logf("the hand pick is mediaIndex %s", mediaIndex)
			// What minutes of watching the pick leave behind.
			x.age(30 * time.Second) // the player still holds its session
			if err := x.f.srv.state().Progress(t.Context(), ownerUser.ID, x.title.Key, 10*time.Minute, x.title.Runtime, "playing"); err != nil {
				t.Fatal(err)
			}
			if err := x.rs.RecordViewerChoice(t.Context(), ownerUser.ID, &x.title, "", releases[1], nil); err != nil {
				t.Fatal(err)
			}
			session := "first"
			if tc.resume {
				if rec := x.request(t, "/video/:/transcode/universal/stop?session=first", playedLAN, "X-Plex-Session-Identifier", "first"); rec.Code != http.StatusOK {
					t.Fatalf("stop %d", rec.Code)
				}
				x.age(time.Hour)
				session = "second"
				x.detailSubs(t, playedLAN)
				x.drainWarm(t)
			}
			if got := live(url.Values{"mediaIndex": {"0"}, "session": {session}, "offset": {"600"}}, session); got != tc.want {
				t.Fatalf("Play opened %s, want %s", got, tc.want)
			}
			if _, kept := x.rs.ViewerChoiceFor(ownerUser.ID, x.title.Key); kept != tc.resume {
				t.Fatalf("hand pick kept = %v, want %v", kept, tc.resume)
			}
		})
	}
}
