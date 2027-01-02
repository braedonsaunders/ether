package app

import (
	"encoding/json"
	"fmt"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/plugins"
)

func TestUpcomingEventsAcrossClients(t *testing.T) {
	ctx := t.Context()
	a := setupTestAppConfigured(t, true, Options{fixtureDisableAvailability: true, fixtureEphemeralFrontendPorts: true}, func(cfg *config.Config) {
		cfg.Catalog.TMDBDisabled = true
		cfg.Frontends = map[string]config.Frontend{
			"jellyfin": {Enabled: true, Settings: map[string]any{"port": float64(0), "discovery": false}},
			"emby":     {Enabled: true, Settings: map[string]any{"port": float64(0), "discovery": false}},
			"silo":     {Enabled: true, Settings: map[string]any{"port": float64(0), "discovery": false}},
			"vela":     {Enabled: true},
		}
	})
	start := time.Now().UTC().Add(26 * time.Hour).Truncate(time.Minute)
	league := core.LiveEventLeague{ID: "beta", Name: "Beta Cup", Abbr: "BET"}
	schedule, err := json.Marshal(core.LiveEventsResponse{NextPollSec: 30, Events: []core.LiveEvent{
		{ID: "later", Feed: "main", League: league, Title: "Second vs Third", Start: start.Add(2 * time.Hour).Format(time.RFC3339), Status: core.LiveEventStatus{State: core.LiveEventStatePre}},
		{ID: "soon", Feed: "main", League: league, Title: "East vs West", Start: start.Format(time.RFC3339), Venue: "Grand Arena",
			Status: core.LiveEventStatus{State: core.LiveEventStatePre}, Broadcasts: []core.LiveEventBroadcast{{Name: "NET1", Kind: "tv"}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	mgr := a.pluginsRT.mgr
	const pluginID = "community.example.live"
	preview, err := mgr.PreviewInstall(ctx, plugins.Source{Kind: "studio", Manifest: []byte(`{
		"id": "` + pluginID + `", "version": "1.0.0", "name": "Example Live", "description": "Generic live events plugin.",
		"ether": {"protocol": 1, "kind": "extension", "capabilities": ["live_events"], "summary": "$t:summary",
			"permissions": {"viewers": {"identity": "granted_viewers"}},
			"runtime": {"kind": "hosted", "entry": "plugin.js"}, "strings": {"en": "i18n/en.json"},
			"contributes": {"liveFeeds": [{"id": "main", "title": "$t:feed_title", "minIntervalSec": 15, "entityKinds": ["entrant"]}]}}}`),
		Files: map[string][]byte{"plugin.js": []byte(`function handle(req) { return {status: 200, body: req.path.indexOf("/live/") < 0 ? {status: "ok"} : ` + string(schedule) + `}; }`), "i18n/en.json": []byte(`{"summary":"Live updates","feed_title":"Main Feed"}`)}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Install(ctx, preview, plugins.InstallOptions{AcceptAddedPermissions: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.personalize.SavePage(ctx, core.RowPage{Key: core.PageHome, Rows: []core.Row{
		{Source: core.RowSource{Kind: core.UpcomingEvents}, Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: 1}},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "server-token"); err != nil {
		t.Fatal(err)
	}
	const plexID = 740
	if err := a.users.SyncFriends(ctx, []plextv.Friend{{PlexID: plexID, Username: "fan", Token: "fan-token", AllLibs: true}}); err != nil {
		t.Fatal(err)
	}
	viewer := a.users.ActivePlexUserByPlexID(plexID)
	grantPlugin := func(viewers ...int64) {
		t.Helper()
		if err := mgr.SetGrants(ctx, pluginID, plugins.Grants{Viewers: viewers}); err != nil {
			t.Fatal(err)
		}
	}
	grantPlugin(viewer.ID)
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(5 * time.Millisecond) {
		events, pending, err := a.upcomingEvents(ctx, viewer, core.HubContext{}, 24)
		if err != nil {
			t.Fatal(err)
		}
		if !pending && len(events) == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("schedule = %+v, pending %t", events, pending)
		}
	}
	a.frontends.control.Reconcile(a.frontends.ctx, a.cfg.Read())
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	headers := map[string]map[string]string{}
	for _, app := range []string{"jellyfin", "emby", "silo", "vela"} {
		device := core.Device{ID: "events-" + app}
		token, err := grants.Issue(ctx, viewer.ID, nil, app, device)
		if err != nil {
			t.Fatal(err)
		}
		switch app {
		case "jellyfin", "emby":
			headers[app] = map[string]string{"Authorization": fmt.Sprintf(`MediaBrowser Client="Fixture", Device="TV", DeviceId=%q, Version="10.9.0", Token=%q`, device.ID, token)}
		case "silo":
			headers[app] = map[string]string{"Authorization": "Bearer " + token, "X-Profile-Id": strconv.FormatInt(viewer.ID, 10), "X-Silo-Device-Id": device.ID}
		default:
			headers[app] = map[string]string{"Authorization": "Bearer " + token, "X-Vela-Device-Id": device.ID}
		}
	}
	fetch := func(app, path string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
		r.Host, r.RemoteAddr = "localhost:32400", "127.0.0.1:40100"
		for key, value := range headers[app] {
			r.Header.Set(key, value)
		}
		w := httptest.NewRecorder()
		a.Handler().ServeHTTP(w, r)
		return w
	}
	get := func(app, path string, into any) {
		t.Helper()
		w := fetch(app, path)
		if err := json.Unmarshal(w.Body.Bytes(), into); w.Code != http.StatusOK || err != nil {
			t.Fatalf("%s: HTTP %d, %v: %.1500s", path, w.Code, err, w.Body)
		}
	}
	poster := func(app, path string) {
		t.Helper()
		w := fetch(app, path)
		if _, err := jpeg.DecodeConfig(w.Body); w.Code != http.StatusOK || err != nil {
			t.Errorf("%s poster: HTTP %d %s, %v", app, w.Code, w.Header().Get("Content-Type"), err)
		}
	}
	summary := func(app, text string) {
		t.Helper()
		for _, want := range []string{"Beta Cup", "Venue: Grand Arena", "On NET1", "not playable yet"} {
			if !strings.Contains(text, want) {
				t.Errorf("%s summary %q lacks %q", app, text, want)
			}
		}
	}
	user, err := ids.GUID(ids.User, viewer.ID)
	if err != nil {
		t.Fatal(err)
	}
	item := ids.RatingKeyGUID(core.EventKey(pluginID + ":main:soon"))
	names := []string{"East vs West", "Second vs Third"}

	type mediaBrowserItem struct {
		ID, Name, Type, Overview, PlayAccess, LocationType string
		IsPlaceHolder                                      bool
		ImageTags                                          map[string]string
		PrimaryImageAspectRatio                            float64
	}
	mediaBrowserRow := func(app string) string {
		var views struct{ Items []mediaBrowserItem }
		get(app, "/"+app+"/Users/"+user+"/Views", &views)
		for _, view := range views.Items {
			if view.Name == "Upcoming events" {
				return view.ID
			}
		}
		return ""
	}
	for _, app := range []string{"jellyfin", "emby"} {
		row := mediaBrowserRow(app)
		if row == "" {
			t.Fatalf("%s has no Upcoming events row", app)
		}
		var latest []mediaBrowserItem
		get(app, "/"+app+"/Users/"+user+"/Items/Latest?ParentId="+row, &latest)
		var page, resume struct{ Items []mediaBrowserItem }
		get(app, "/"+app+"/Users/"+user+"/Items?ParentId="+row, &page)
		get(app, "/"+app+"/Users/"+user+"/Items/Resume?ParentId="+row, &resume)
		if len(resume.Items) != 0 {
			t.Errorf("%s offers to resume events: %+v", app, resume.Items)
		}
		for from, items := range map[string][]mediaBrowserItem{"home": latest, "view all": page.Items} {
			var got []string
			for _, it := range items {
				got = append(got, it.Name)
			}
			if !slices.Equal(got, names) {
				t.Errorf("%s %s lists %q, want %q", app, from, got, names)
			}
		}
		var detail mediaBrowserItem
		get(app, "/"+app+"/Users/"+user+"/Items/"+item, &detail)
		if detail.Name != names[0] || detail.Type != "Movie" || !detail.IsPlaceHolder || app == "jellyfin" && detail.PlayAccess != "None" {
			t.Errorf("%s details = %+v", app, detail)
		}
		summary(app, detail.Overview)
		if ratio := detail.PrimaryImageAspectRatio; ratio < 0.6 || ratio > 0.7 {
			t.Errorf("%s crops the poster to %v", app, ratio)
		}
		if app == "jellyfin" && !strings.Contains(detail.Overview, "\n\nVenue: Grand Arena\n\nOn NET1") {
			t.Errorf("jellyfin joins the lines of %q", detail.Overview)
		}
		poster(app, "/"+app+"/Items/"+item+"/Images/Primary?maxHeight=300&tag="+detail.ImageTags["Primary"])
		if w := fetch(app, "/"+app+"/Items/"+item+"/PlaybackInfo?UserId="+user); strings.Contains(w.Body.String(), "TranscodingUrl") || strings.Contains(w.Body.String(), "DirectStreamUrl") {
			t.Errorf("%s offers playback: %.500s", app, w.Body)
		}
	}

	// Jellyfin Web opens a folder of films under "Recently Added Movies". A channel is a
	// list under its own name, and stays out of the tiles of the libraries.
	native := headers["jellyfin"]
	headers["jellyfin"] = map[string]string{"Authorization": strings.Replace(native["Authorization"], `Client="Fixture"`, `Client="Jellyfin Web"`, 1)}
	var webViews struct {
		Items []struct {
			ID, Name, Type string
			CollectionType *string
		}
	}
	get("jellyfin", "/jellyfin/Users/"+user+"/Views", &webViews)
	webRow := ""
	for _, view := range webViews.Items {
		if view.Name != "Upcoming events" {
			continue
		}
		if webRow = view.ID; view.Type != "Channel" || view.CollectionType != nil {
			t.Errorf("Jellyfin Web gets the row as %+v", view)
		}
	}
	var webPage struct{ Items []mediaBrowserItem }
	get("jellyfin", "/jellyfin/Users/"+user+"/Items?ParentId="+webRow+"&SortBy=&Fields=SortName", &webPage)
	if webRow == "" || len(webPage.Items) != 2 || webPage.Items[0].Name != names[0] {
		t.Errorf("Jellyfin Web's page of row %q = %+v", webRow, webPage.Items)
	}
	var branding struct{ CustomCSS string }
	get("jellyfin", "/jellyfin/Branding/Configuration", &branding)
	if !strings.Contains(branding.CustomCSS, `[data-type="Channel"]`) {
		t.Error("Jellyfin Web shows the row among the tiles of the libraries")
	}
	headers["jellyfin"] = native

	type siloItem struct {
		Title, Overview string
		PosterURL       string `json:"poster_url"`
		Versions        []any
	}
	type siloHome struct {
		Sections []struct {
			ID, Title string
			Items     []siloItem
		}
	}
	var home siloHome
	get("silo", "/silo/api/v2/home/sections", &home)
	if len(home.Sections) != 1 || home.Sections[0].Title != "Upcoming events" || len(home.Sections[0].Items) != 2 || home.Sections[0].Items[0].Title != names[0] {
		t.Fatalf("silo home = %+v", home)
	}
	var siloDetail siloItem
	get("silo", "/silo/api/v2/catalog/items/"+item, &siloDetail)
	if siloDetail.Title != names[0] || len(siloDetail.Versions) != 0 {
		t.Errorf("silo details = %+v", siloDetail)
	}
	summary("silo", siloDetail.Overview)
	poster("silo", siloDetail.PosterURL)

	type velaTitle struct {
		Name, Summary string
		Year          int
		CanPlay       bool
		Event         struct{ Label, League, StartsAt string }
		Artwork       []struct {
			Kind  string
			Sizes []struct{ URL string }
		}
	}
	type velaRows struct {
		Items []struct {
			Name  string
			Items []struct{ Title velaTitle }
		}
	}
	var rows velaRows
	get("vela", "/vela/v0/rows", &rows)
	if len(rows.Items) != 1 || rows.Items[0].Name != "Upcoming events" || len(rows.Items[0].Items) != 2 || rows.Items[0].Items[0].Title.Name != names[0] {
		t.Fatalf("vela home = %+v", rows)
	}
	var velaDetail struct{ Title velaTitle }
	get("vela", "/vela/v0/titles/"+item, &velaDetail)
	if velaDetail.Title.Name != names[0] || velaDetail.Title.CanPlay || len(velaDetail.Title.Artwork) == 0 {
		t.Fatalf("vela details = %+v", velaDetail)
	}
	summary("vela", velaDetail.Title.Summary)
	poster("vela", velaDetail.Title.Artwork[0].Sizes[0].URL)
	// Vela names the league where a film says so, and writes the time itself: neither
	// the row nor the poster, which is the same for everybody, may give the server's.
	card := rows.Items[0].Items[0].Title
	for from, title := range map[string]velaTitle{"row": card, "page": velaDetail.Title} {
		if title.Year != 0 || title.Event.Label != "BET" || title.Event.League != "Beta Cup" || title.Event.StartsAt != start.Format(time.RFC3339) {
			t.Errorf("vela's %s has %+v, year %d", from, title.Event, title.Year)
		}
	}
	if strings.Contains(card.Summary, start.Local().Format("3:04 PM")) {
		t.Errorf("vela's card gives the server's time: %q", card.Summary)
	}
	for _, zone := range []string{"Asia/Tokyo", "America/Toronto"} {
		location, err := time.LoadLocation(zone)
		if err != nil {
			t.Fatal(err)
		}
		get("vela", "/vela/v0/titles/"+item+"?timezone="+zone, &velaDetail)
		if want := start.In(location).Format("3:04 PM MST"); !strings.Contains(velaDetail.Title.Summary, want) {
			t.Errorf("vela's page in %s says %q, want %q", zone, velaDetail.Title.Summary, want)
		}
	}

	// Events belong to no library, so limiting a viewer to some keeps them.
	scoped := *viewer
	scoped.AllowedLibraries = []core.LibraryID{core.LibraryMovies}
	if err := a.users.UpdateUser(ctx, scoped); err != nil {
		t.Fatal(err)
	}
	for app, paths := range map[string][]string{
		"jellyfin": {"/jellyfin/Users/" + user + "/Items/" + item}, "emby": {"/emby/Users/" + user + "/Items/" + item},
		"silo": {"/silo/api/v2/home/sections", "/silo/api/v2/catalog/items/" + item}, "vela": {"/vela/v0/rows", "/vela/v0/titles/" + item},
	} {
		for _, path := range paths {
			if w := fetch(app, path); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), names[0]) {
				t.Errorf("%s loses events for a viewer limited to one library: HTTP %d %.500s", path, w.Code, w.Body)
			}
		}
	}

	details := map[string]string{
		"jellyfin": "/jellyfin/Users/" + user + "/Items/" + item, "emby": "/emby/Users/" + user + "/Items/" + item,
		"silo": "/silo/api/v2/catalog/items/" + item, "vela": "/vela/v0/titles/" + item,
	}
	grantPlugin()
	for app, path := range details {
		if w := fetch(app, path); w.Code == http.StatusOK {
			t.Errorf("%s shows an event of a plugin the viewer may not use: %.500s", app, w.Body)
		}
	}
	grantPlugin(viewer.ID)

	// A content rating limit hides events: feeds do not say what suits a child.
	limited := *viewer
	limited.MaxContentRating = "PG"
	if err := a.users.UpdateUser(ctx, limited); err != nil {
		t.Fatal(err)
	}
	for app, path := range details {
		if w := fetch(app, path); w.Code == http.StatusOK {
			t.Errorf("%s shows an event past a rating limit: %.500s", app, w.Body)
		}
	}
	for _, app := range []string{"jellyfin", "emby"} {
		// These apps answer with their last folder list while a new one is built.
		row := mediaBrowserRow(app)
		if row != "" {
			if w := fetch(app, "/"+app+"/Users/"+user+"/Items?ParentId="+row); strings.Contains(w.Body.String(), names[0]) {
				t.Errorf("%s opens the row past a rating limit: %.500s", app, w.Body)
			}
		}
		for deadline := time.Now().Add(time.Minute); row != "" && time.Now().Before(deadline); row = mediaBrowserRow(app) {
			time.Sleep(20 * time.Millisecond)
		}
		if row != "" {
			t.Errorf("%s lists the row past a rating limit", app)
		}
	}
	for app, path := range map[string]string{"silo": "/silo/api/v2/home/sections", "vela": "/vela/v0/rows"} {
		if w := fetch(app, path); strings.Contains(w.Body.String(), names[0]) {
			t.Errorf("%s lists the row past a rating limit: %.500s", app, w.Body)
		}
	}
}
