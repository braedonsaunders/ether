package plex

import (
	"net/url"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// Shuffling a show longer than one queue window draws from all of its
// episodes. Only the first window used to be shuffled, so later seasons
// never came up.
func TestShuffleDrawsFromAWholeLongShow(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	const total = maxExpand + 100
	late := map[string]bool{}
	var keys []core.RatingKey
	for n := 1; n <= total; n++ {
		ep := bbE1
		ep.Key, ep.Episode = core.EpisodeKey(breakingBad.Key.TMDB(), 1, n), n
		f.catalog.titles[ep.Key] = ep
		keys = append(keys, ep.Key)
		if n > maxExpand {
			late[ep.Key.String()] = true
		}
	}
	f.catalog.children[bbS1.Key] = keys
	path := "/playQueues?type=video&shuffle=1&uri=" + url.QueryEscape("server://"+f.srv.identity().MachineIdentifier+"/com.plexapp.plugins.library/library/metadata/"+breakingBad.Key.String())
	for range 80 {
		rec := f.request(t, "POST", path, map[string]string{"Accept": "application/json"})
		if rec.Code != 200 {
			t.Fatalf("code %d: %s", rec.Code, rec.Body.String())
		}
		mc := decodeJSON(t, rec)
		if mc["playQueueTotalCount"] != float64(total) {
			t.Fatalf("total %v, want %d", mc["playQueueTotalCount"], total)
		}
		if selected, _ := mc["playQueueSelectedMetadataItemID"].(string); late[selected] {
			return
		}
	}
	t.Fatalf("80 shuffles never started on an episode after the first %d", maxExpand)
}

func TestShuffleWindowKeepsSourceOrder(t *testing.T) {
	var keys []frontend.RatingKey
	for n := 1; n <= maxExpand+100; n++ {
		keys = append(keys, core.EpisodeKey(7, 1, n))
	}
	window, omitted := shuffleWindowKeys(keys)
	if len(window) != maxExpand || omitted != 100 {
		t.Fatalf("window %d, omitted %d", len(window), omitted)
	}
	at := 0
	for _, key := range window {
		for at < len(keys) && keys[at] != key {
			at++
		}
		if at == len(keys) {
			t.Fatalf("%s is repeated or out of order", key)
		}
		at++
	}
	if short, omitted := shuffleWindowKeys(keys[:3]); len(short) != 3 || omitted != 0 {
		t.Fatal(short, omitted)
	}
}
