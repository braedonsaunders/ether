package availability

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
	"github.com/braedonsaunders/ether/internal/resolver"
)

// The rows of an earlier version lack what the rule asks for: the listed date, the group
// in a copy's name, the country, the end of the season, the other titles. None of that takes an episode away
// that is shown. A copy from before the listed day does, as it should.
func TestWhatAnEarlierVersionDidntStoreTakesNothingAway(t *testing.T) {
	for _, c := range []struct {
		why, copy, posted string
		as                func(x *episodeServer, episode core.RatingKey) // how the row was left
		stays, plays      bool
	}{
		{"a fake two days before the listed day", "Earlier Reef S02E01 1080p WEB h264", "2026-12-11 12:00", nil, false, false},
		// The copy itself is a fake all the same, so it doesn't play.
		{"the other titles were never read", "Earlier Reef S02E01 1080p WEB h264", "2026-12-11 12:00", func(x *episodeServer, episode core.RatingKey) {
			x.exec(`DELETE FROM catalog_alt_titles`)
		}, true, false},
		{"the moment of opening stands in the place of the date", "Earlier Reef S02E01 1080p WEB h264", "2026-12-12 20:00", func(x *episodeServer, episode core.RatingKey) {
			opened := x.at("2026-12-12 21:00").Unix()
			x.exec(`INSERT INTO catalog_episode_release(key,earliest_ts) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET earliest_ts=excluded.earliest_ts`, int64(episode), opened)
			x.exec(`UPDATE catalog_titles SET released_ts=? WHERE key=?`, opened, int64(episode))
			x.exec(`DELETE FROM catalog_episode_provider_air WHERE key=?`, int64(episode))
		}, true, true},
		{"the group wasn't read", "[Quayside] Earlier Reef S02E01 1080p WEB h264", "2026-12-11 12:00", func(x *episodeServer, episode core.RatingKey) {
			var raw string
			if err := x.svc.db.QueryRow(`SELECT payload FROM availability_releases WHERE rating_key=?`, int64(episode)).Scan(&raw); err != nil {
				x.t.Fatal(err)
			}
			var r core.Release
			if err := json.Unmarshal([]byte(raw), &r); err != nil {
				x.t.Fatal(err)
			}
			if r.Info.Group == "" {
				x.t.Fatal("this version doesn't read the group either")
			}
			r.Info.Group = ""
			left, _ := json.Marshal(r)
			x.exec(`UPDATE availability_releases SET payload=? WHERE rating_key=?`, string(left), int64(episode))
		}, true, true},
		{"the country isn't known", "Earlier Reef S02E01 1080p WEB h264", "2026-12-13 02:00", func(x *episodeServer, episode core.RatingKey) {
			x.exec(`DELETE FROM catalog_countries`)
		}, true, true},
		{"nobody knows when the season ends", "Earlier.Reef.S02.1080p.WEB.H264-QUAY", "2026-12-13 08:00", nil, true, true},
		{"no posting time", "Earlier Reef S02E01 1080p WEB h264", "", nil, true, true},
	} {
		t.Run(c.why, func(t *testing.T) {
			x := newEpisodeServer(t, time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC))
			ctx, feed := t.Context(), x.FeedSources()[0]
			x.series(1, "Earlier Reef", "2026-12-13", "")
			x.exec(`INSERT INTO catalog_alt_titles(key,title) VALUES(?,'Frueheres Riff')`, int64(core.ShowKey(1)))
			episode := core.EpisodeKey(1, 2, 1)
			title, err := x.cat.CachedTitle(ctx, episode)
			if err != nil {
				t.Fatal(err)
			}
			r := x.post(c.copy)
			r.PubDate, x.posts = x.at(c.posted), nil
			if err := x.svc.remember(ctx, feed, *title, r, x.svc.policy()); err != nil {
				t.Fatal(err)
			}
			if err := x.svc.openGate(ctx, x.svc.currentGatePolicy(), episode, feed.ID, x.now.Unix()); err != nil {
				t.Fatal(err)
			}
			if c.as != nil {
				c.as(x, episode)
				x.cat.CatalogueSourcesChanged() // what it remembers of the rows is old
			}
			for range 5 {
				if err := x.svc.Cycle(ctx); err != nil {
					t.Fatal(err)
				}
				if got := x.sees(1, 2, 1); c.stays && !got {
					t.Fatalf("taken away at %s", x.now.Format("15:04"))
				}
				x.now = x.now.Add(5 * time.Minute)
			}
			if !x.svc.episodesRejudged {
				t.Fatal("it was never judged again")
			}
			if got := x.sees(1, 2, 1); got != c.stays {
				t.Errorf("shown=%v, want %v", got, c.stays)
			}
			if title, err = x.cat.CachedTitle(ctx, episode); err != nil {
				t.Fatal(err)
			}
			if got, err := x.plays(title); (got == r.Name) != c.plays {
				t.Errorf("plays %q, %v; want the copy: %v", got, err, c.plays)
			}
		})
	}
}

// What was closed because the group in a copy's name was missing opens again without
// anything new coming.
func TestAnEpisodeClosedForAMissingGroupOpensAgain(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC))
	ctx, feed := t.Context(), x.FeedSources()[0]
	x.series(1, "Earlier Reef", "2026-12-14")
	episode := core.EpisodeKey(1, 2, 1)
	title, err := x.cat.CachedTitle(ctx, episode)
	if err != nil {
		t.Fatal(err)
	}
	r := x.post("[Quayside] Earlier Reef S02E01 1080p WEB h264")
	r.PubDate, x.posts = x.at("2026-12-13 08:00"), nil
	r.Info = releaseparse.Parse(r.Name)
	r.Info.Group = ""
	if err := x.svc.remember(ctx, feed, *title, r, x.svc.policy()); err != nil {
		t.Fatal(err)
	}
	x.exec(`UPDATE availability_releases SET state='policy',reason=?,next_check=? WHERE rating_key=?`, releasepolicy.PostedBeforeBroadcast, x.now.Add(20*time.Hour).Unix(), int64(episode))
	x.exec(`INSERT INTO availability_gate(policy,rating_key,first_playable_at,source_id,updated_at,closed) VALUES(?,?,0,'',?,1)`, x.svc.currentGatePolicy(), int64(episode), x.now.Unix())
	if x.sees(1, 2, 1) {
		t.Fatal("it isn't closed")
	}
	x.until("2026-12-13 12:20")
	if !x.sees(1, 2, 1) {
		t.Error("its real copy has been here all along, and it stays hidden")
	}
}

type noSource struct{}

func (noSource) Name() string { return "none" }
func (noSource) Search(context.Context, core.SearchRequest) ([]core.Release, error) {
	return nil, nil
}
func (noSource) FetchNZB(context.Context, core.Release) ([]byte, error) { return []byte("nzb"), nil }
func (noSource) Check(context.Context, []byte) (bool, error)            { return true, nil }

// plays presses Play when nothing but the saved copies is there.
func (x *episodeServer) plays(title *core.Title) (string, error) {
	res := resolver.New(noSource{}, noSource{}, nil, x.cfg, resolver.Options{Now: func() time.Time { return x.now }, EpisodeFacts: x.cat.EpisodeFacts,
		BroadcastEpisodes: x.cat.BroadcastEpisodes, BroadcastTitles: x.cat.BroadcastTitles, EpisodeNumbers: x.cat.EpisodeNumbers,
		FilmCopies: x.svc.FilmCopies, FilmShown: x.svc.FilmShown, Discovered: x.svc.Candidates})
	defer res.Close()
	played, err := res.Resolve(x.t.Context(), core.ResolveRequest{Title: title, Client: core.ClientCaps{Protocol: "plex"}})
	if err != nil {
		return "", err
	}
	return played.Release.Name, nil
}

// Reading a saved copy again keeps what its source has stated beside the name.
func TestReadingAStoredCopyAgainKeepsWhatItsSourceStated(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC))
	x.series(1, "Earlier Reef", "2026-12-13")
	r := x.post("Earlier.Reef.S02E01.WEB.H264-QUAY")
	x.posts = nil
	r.Info = releaseparse.Parse(r.Name)
	r.Info.Languages, r.Info.Height = []string{"German"}, 2160
	r.Info.Episodes, r.Info.Group = nil, "" // what an earlier version didn't read
	if err := x.svc.retainFeed(t.Context(), x.FeedSources()[0], []core.Release{r}); err != nil {
		t.Fatal(err)
	}
	x.now = x.now.Add(time.Hour)
	if err := x.svc.Cycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	saved := x.svc.FilmCopies(t.Context(), &core.Title{Key: core.EpisodeKey(1, 2, 1), Type: core.TypeEpisode})
	if len(saved) != 1 {
		t.Fatalf("%d copies are tied to the episode", len(saved))
	}
	if got := saved[0].Info; len(got.Languages) != 1 || got.Languages[0] != "German" || got.Height != 2160 || got.Group != "QUAY" || len(got.Episodes) != 1 {
		t.Errorf("saved as %+v", got)
	}
}
