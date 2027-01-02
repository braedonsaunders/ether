package plex

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
)

// A channel with no listings must have the grid's complete current time block
// on Home, while remaining directly tunable by channel identifier.
func TestLiveHomeNoGuideCardAndTune(t *testing.T) {
	for _, client := range []struct{ product, platform, version string }{
		{"Plex for Amazon FireTV", "Kepler", "2025.28.1"},
		{"Plex for Apple TV", "tvOS", "2026.20.0"},
		{"Plex for Android", "Android", "2026.20.0"},
		{"Plex Web", "Chrome", "4.150.0"},
	} {
		t.Run(client.platform, func(t *testing.T) {
			f, _, ch := liveFixtureWithGuide(t, "No listings", "")
			headers := map[string]string{
				"Accept": "application/json", "X-Plex-Product": client.product,
				"X-Plex-Platform": client.platform, "X-Plex-Version": client.version,
			}
			const path = "/hubs/promoted?count=20&excludeContinueWatching=1&contentDirectoryID=1&pinnedContentDirectoryID=1"
			home := decodeJSON(t, f.request(t, http.MethodGet, path, headers))
			var card map[string]any
			rows, _ := home["Hub"].([]any)
			for _, row := range rows {
				h := row.(map[string]any)
				if h["hubIdentifier"] == liveHomeHubID {
					card = h["Metadata"].([]any)[0].(map[string]any)
				}
			}
			if card == nil {
				t.Fatal("missing On Now channel on promoted Home")
			}
			grid := decodeJSON(t, f.request(t, http.MethodGet, liveProviderPath+"/grid?channelGridKey="+url.QueryEscape(ch.ID), headers))
			block := grid["Metadata"].([]any)[0].(map[string]any)
			broadcast := block["Media"].([]any)[0].(map[string]any)
			media := card["Media"].([]any)[0].(map[string]any)
			start, end := broadcast["beginsAt"].(float64), broadcast["endsAt"].(float64)
			if start != float64(fixedNow.UTC().Truncate(24*time.Hour).Unix()) || end-start != 86_400 ||
				media["beginsAt"] != start || media["endsAt"] != end ||
				card["duration"] != nil || media["duration"] != nil || card["onAir"] != nil || media["onAir"] != true {
				t.Errorf("Home window %v..%v, duration %v/%v, onAir %v/%v, grid %.0f..%.0f",
					media["beginsAt"], media["endsAt"], card["duration"], media["duration"], card["onAir"], media["onAir"], start, end)
			}
			images, _ := card["Image"].([]any)
			if len(images) != 1 || images[0].(map[string]any)["type"] != "clearLogo" ||
				images[0].(map[string]any)["url"] != card["thumb"] || card["thumb"] != media["channelThumb"] {
				t.Error("Home needs the channel thumbnail as a clearLogo image")
			}
			if card["ratingKey"] != "channel-"+ch.ID || card["key"] != liveProviderPath+"/channels/"+ch.ID ||
				card["type"] != "clip" || card["guid"] != "ether://livetv/channel/"+ch.ID ||
				card["live"] != true || card["dvrChannel"] != true || card["skipDetails"] != true ||
				media["channelIdentifier"] != ch.ID || media["gridKey"] != ch.ID {
				t.Fatal("Home lost the channel identity or direct-tune flags")
			}
			tune := f.request(t, http.MethodPost, "/livetv/dvrs/1/channels/"+url.PathEscape(media["channelIdentifier"].(string))+"/tune", headers)
			if tune.Code != http.StatusOK || tune.Header().Get("X-Plex-Activity") == "" {
				t.Fatalf("tune from Home returned %d without an active subscription", tune.Code)
			}
			sub := decodeJSON(t, tune)["MediaSubscription"].([]any)[0].(map[string]any)
			grab := sub["MediaGrabOperation"]
			if client.platform == "tvOS" || client.platform == "Android" {
				grab = grab.([]any)[0]
			}
			video := grab.(map[string]any)["Metadata"].(map[string]any)
			if video["Media"].([]any)[0].(map[string]any)["channelIdentifier"] != ch.ID {
				t.Fatal("tune did not return the selected channel")
			}
		})
	}
}

func TestLiveHomeNoGuideExpiry(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	midnight := time.Date(2026, 10, 19, 0, 0, 0, 0, time.UTC)
	for _, now := range []time.Time{midnight.Add(-time.Second), midnight} {
		f.srv.setTestNow(func() time.Time { return now })
		ctx, expiry := responseexpiry.Track(t.Context(), nil)
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/hubs/promoted", nil)
		row := f.srv.liveHomeShelf(r, frontend.LiveHomeFavourites, frontend.LiveHomeShelf{
			Channels: []frontend.LiveTVChannel{{ID: "7", Name: "Seven"}},
		})
		want := now.Truncate(24 * time.Hour).Add(24 * time.Hour)
		card := row.Metadata[0]
		// Home compares the start to a real programme when checking permissions.
		if card.LiveStart != 0 || card.LiveEnd != want.Unix() || !expiry.Until().Equal(want) {
			t.Fatalf("at %v got start %d, end %d, expiry %v, want a channel until %v", now, card.LiveStart, card.LiveEnd, expiry.Until(), want)
		}
	}
}

type liveHomeLineup struct {
	discoveryLineup
	asked []string
}

func (l *liveHomeLineup) LiveHomeShelves(_ context.Context, _ *frontend.Viewer, now time.Time, _ int, kinds ...string) (map[string]frontend.LiveHomeShelf, error) {
	l.asked = append(l.asked, kinds...)
	out := map[string]frontend.LiveHomeShelf{}
	for _, kind := range kinds {
		out[kind] = frontend.LiveHomeShelf{
			Channels: []frontend.LiveTVChannel{{ID: "7", Number: "7", Name: "Seven", Enabled: true}, {ID: "9", Number: "9", Name: "Nine", Enabled: true}, {ID: "11", Number: "11", Name: "No guide", Enabled: true}},
			Programmes: []frontend.LiveTVProgramme{
				{ID: "7-now", ChannelID: "7", Start: now.Add(-time.Hour), End: now.Add(time.Hour), Item: frontend.LiveTVItem{Title: "On now"}},
				{ID: "9-later", ChannelID: "9", Start: now.Add(time.Hour), End: now.Add(2 * time.Hour), Item: frontend.LiveTVItem{Title: "Later"}},
			},
		}
	}
	return out, nil
}

func (*liveHomeLineup) NoteClientActivity() {}

func (*liveHomeLineup) LiveHomeRevision(context.Context, *frontend.Viewer) string { return "1" }

// The paging key of a themed Live now shelf lists the airings on now for
// that row only, and a channel without a guide; rows that are not Live now sources are not found.
func TestLiveHomeRowRoute(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	l := &liveHomeLineup{}
	f.srv.setLiveTV(l)
	f.srv.setTestSubscription(true)

	rec := f.get(t, liveProviderPath+"/home/"+frontend.LiveHomeFavourites, jsonAccept...)
	if rec.Code != http.StatusOK {
		t.Fatalf("favourites row: %d %s", rec.Code, rec.Body.String())
	}
	mc := decodeShelfContainer(t, rec.Body.Bytes())
	if mc.Size != 2 || len(mc.Metadata) != 2 || mc.Metadata[0].RatingKey != "7-now" || mc.Metadata[1].RatingKey != "channel-11" {
		t.Fatalf("favourites row: size %d, %d cards", mc.Size, len(mc.Metadata))
	}
	if len(l.asked) != 1 || l.asked[0] != frontend.LiveHomeFavourites {
		t.Fatalf("asked for rows %v", l.asked)
	}
	if rec := f.get(t, liveProviderPath+"/home/not-a-live-row", jsonAccept...); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown row: %d", rec.Code)
	}
}
