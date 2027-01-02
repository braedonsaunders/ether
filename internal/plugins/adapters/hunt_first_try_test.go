package adapters_test

import (
	"encoding/json"
	"net/http"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
)

// Hunt (works only at the second try): the first opening of a plugin
// facet bucket in a MediaBrowser app (Jellyfin/Emby) must wait for the
// fill's first stored page like every other frontend does, instead of
// answering at once with only what happens to be stored — usually an
// empty page the app shows as "no items", with the titles appearing
// only when the person backs out and opens it again.
func TestHuntMediaBrowserFirstOpenWaitsForFirstExpandedPage(t *testing.T) {
	synctest.Test(t, testHuntMediaBrowserFirstOpenWaitsForFirstExpandedPage)
}

func testHuntMediaBrowserFirstOpenWaitsForFirstExpandedPage(t *testing.T) {
	h := newKindTestHarness(t, 0, nil)
	ctx := t.Context()
	const pluginID = "community.example.huntfirstopen"

	releaseExpand := make(chan struct{})
	startedExpand := make(chan struct{}, 1)
	h.rt.mu.Lock()
	h.rt.routes["/ether/v1/kinds/games/expand"] = func(req plugins.Request) (plugins.Response, error) {
		startedExpand <- struct{}{}
		<-releaseExpand
		body, _ := json.Marshal(core.KindExpandResponse{
			Items: []core.KindItem{{
				ID:       "g-expanded",
				Level:    "game",
				Title:    "Luigi's Mansion",
				Playable: true,
				Fields: map[string]json.RawMessage{
					"voiceCast": json.RawMessage(`["Charles Martinet"]`),
				},
			}},
		})
		return plugins.Response{Status: http.StatusOK, Body: body}, nil
	}
	h.rt.mu.Unlock()

	installStudioManifest(t, h.mgr, gamesExpandManifest(pluginID, map[string]any{
		"facets": []string{"voiceCast"},
	}), gamesExpandLocaleFiles())

	var gameLib core.Library
	for _, lib := range mustListLibs(t, h.libs) {
		if lib.PluginID == pluginID {
			gameLib = lib
		}
	}
	if _, err := h.mgr.HostFor(pluginID).KindUpsert(ctx, "games", []core.KindItem{{
		ID:       "g1",
		Level:    "game",
		Title:    "Super Mario 64",
		Playable: true,
		Fields: map[string]json.RawMessage{
			"voiceCast": json.RawMessage(`["Charles Martinet"]`),
		},
	}}); err != nil {
		t.Fatalf("KindUpsert: %v", err)
	}
	fp, err := h.catalog.FacetPeople(ctx, gameLib, "voiceCast", "name", "", 0, 10)
	if err != nil || len(fp.Items) != 1 {
		t.Fatalf("FacetPeople = %+v, err=%v", fp, err)
	}
	personID := fp.Items[0].PersonID

	// A first-open wait long enough that a waiting read cannot finish on
	// its own while the plugin is still gated.
	defer adapters.SetFirstOpenWait(30 * time.Second)()
	exp := h.experienceFor(t, "jellyfin")
	viewer := h.users[1]
	viewID := strconv.FormatInt(int64(gameLib.ID), 10)

	type result struct {
		page core.Page
		err  error
	}
	done := make(chan result, 1)
	q := frontend.ItemQuery{
		MediaBrowserTypes: true,
		Filter:            core.Filter{Person: personID},
		Limit:             10,
	}
	go func() {
		page, err := exp.LibraryItems(ctx, viewer, core.Device{}, viewID, q)
		done <- result{page, err}
	}()

	synctest.Wait()
	select {
	case <-startedExpand:
	default:
		t.Fatal("expected the expansion handler to start")
	}
	select {
	case got := <-done:
		t.Fatalf("first MediaBrowser open answered while the fill was still running: page=%+v err=%v; the app shows this stored-only page as final and the expanded titles appear only on a second open", got.page, got.err)
	default:
	}

	close(releaseExpand)
	synctest.Wait()
	var got result
	select {
	case got = <-done:
	default:
		t.Fatal("first MediaBrowser open did not answer after the fill was released")
	}
	if got.err != nil {
		t.Fatalf("first MediaBrowser open: %v", got.err)
	}
	if len(got.page.Items) != 2 {
		t.Fatalf("first MediaBrowser open = %d items, want the stored and the expanded title", len(got.page.Items))
	}
}
