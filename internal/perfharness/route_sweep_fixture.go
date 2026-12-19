package perfharness

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

func sweepDiscoverString(variable, field string) func(map[string]string, []byte) {
	return func(vars map[string]string, body []byte) {
		var response map[string]json.RawMessage
		var value string
		if json.Unmarshal(body, &response) == nil && json.Unmarshal(response[field], &value) == nil && value != "" {
			vars[variable] = value
		}
	}
}

// SweepStudio is assigned to the sweep's released movie fixture.
const SweepStudio = "Sweep Studio"

// SweepVelaTitleRow is the stocked Home title row visited by the sweep.
const SweepVelaTitleRow = "rmatmovi0"

func sweepFixtureSteps(client Client) []Step {
	switch client.Surface {
	case "console":
		return []Step{
			{Name: "sweep console movie", Method: http.MethodPost, Path: "/catalog/browse?type=movie&sort=title&limit=24", Discover: func(vars map[string]string, body []byte) {
				values := map[string]string{}
				discoverConsoleKey(values, body)
				setOnce(vars, "consoleMovieKey", values["consoleKey"])
			}},
			{Name: "sweep console show", Method: http.MethodPost, Path: "/catalog/browse?type=show&sort=title&limit=24", Discover: discoverConsoleKey},
			{Name: "sweep console libraries", Method: http.MethodPost, Path: "/libraries/list", Discover: discoverPluginLibrary},
			{Name: "sweep console plugin item", Method: http.MethodPost, Path: "/libraries/{pluginLibrary}/items?limit=24", Discover: discoverMatrixConsoleItem},
			{Name: "sweep collection handle", Method: http.MethodPost, Path: "/collections/list", Discover: func(vars map[string]string, body []byte) {
				var response struct {
					Collections []struct{ ID, Name string }
				}
				if json.Unmarshal(body, &response) == nil {
					for _, item := range response.Collections {
						if item.Name == "Fixture collection 001" {
							setOnce(vars, "sweepCollection", item.ID)
							break
						}
					}
				}
			}},
			{Name: "sweep owner session", Method: http.MethodPost, Path: "/auth/local", Body: `{"username":"{username}","password":"{password}"}`, Discover: sweepDiscoverString("sweepOwner", "token")},
			{Name: "sweep portal contact", Method: http.MethodPut, Path: "/me/contact-info", Body: `{"email":"viewer@example.com"}`, Headers: sweepPortalHeader},
		}
	case "jellyfin", "emby":
		scratchApp := "RouteSweepScratch-" + client.Name
		return []Step{
			{Name: "sweep create scratch API key", Method: http.MethodPost, Path: "/Auth/Keys?App=" + scratchApp, OwnerOnly: true},
			{Name: "sweep reveal scratch API key", Path: "/Auth/Keys", Discover: discoverMatrixMBKey(scratchApp), OwnerOnly: true},
			{Name: "sweep playlist handle", Path: "/Items?IncludeItemTypes=Playlist&Limit=1", Discover: discoverMBItem("matrixPlaylist", "Playlist")},
			{Name: "sweep playlist entry", Path: "/Playlists/{matrixPlaylist}/Items?Limit=1", Discover: discoverMatrixMBPlaylistEntry},
			sweepQuickConnect(),
		}
	case "plex":
		return []Step{
			{Name: "sweep movie studio", Path: "/library/sections/{movieSection}/studio?type=1", Discover: discoverSweepPlexStudio},
			{Name: "sweep named movie collection",
				Path: "/library/sections/{movieSection}/collection?title=Fixture+collection+001&X-Plex-Container-Size=1",
				Discover: func(vars map[string]string, body []byte) {
					// A directory's first entry can change with the number
					// of built-ins, authored lists and franchises in scope.
					// Both sides must use the same authored collection.
					delete(vars, "collectionKey")
					delete(vars, "collectionId")
					discoverPlexItem("collectionKey", "collection")(vars, body)
					setOnce(vars, "collectionId", vars["collectionKey"])
				}},
			sweepPlexHistoryDiscovery(core.MovieKey(SweepAnchorMovie)),
			sweepPlexHubDiscovery(),
		}
	case "vela":
		return []Step{
			{Name: "sweep Vela cast", Path: "/titles/" + ids.RatingKeyGUID(core.MovieKey(SweepAnchorMovie)), Discover: discoverMatrixVelaMovie},
			{Name: "sweep playlists", Path: "/playlists?limit=24", Discover: discoverMatrixVelaID("velaPlaylist")},
			{Name: "sweep playlist entry", Path: "/playlists/{velaPlaylist}?limit=24", Discover: discoverMatrixVelaEntry},
			{Name: "sweep collection handle", Path: "/libraries/{movieLibrary}/collections?limit=1", Discover: discoverMatrixVelaCollection},
			{Name: "sweep rows", Path: "/rows?limit=24", Discover: discoverSweepVelaRows},
		}
	}
	return nil
}

func discoverSweepPlexStudio(vars map[string]string, body []byte) {
	var response struct {
		MediaContainer struct {
			Directory []struct{ Title, Key string }
		}
	}
	// The popular movie detail discovery stores that movie's first studio
	// here, query-escaped ("Sweep+Studio"). In the facet path a '+' is
	// literal and names no studio, so it must never stand in for this key.
	delete(vars, "studio")
	if json.Unmarshal(body, &response) != nil {
		return
	}
	named := len(response.MediaContainer.Directory) > 0
	for _, studio := range response.MediaContainer.Directory {
		if studio.Title == SweepStudio && studio.Key != "" {
			// Percent-encoded spaces work in both the facet path and query.
			vars["studio"] = url.PathEscape(studio.Key)
			return
		}
		named = named && studio.Key != "" && studio.Key == studio.Title
	}
	// The directory lists only the 200 most-counted studios. Sweep Studio
	// has the same 96 movies at both sizes. That ranks it near 60 in the 1×
	// catalogue and past 500 in the 10× one, so it is listed only at 1×.
	// When every listed studio is keyed by its name, Sweep Studio's key is
	// its name too, and both sizes browse the same studio.
	if named {
		vars["studio"] = url.PathEscape(SweepStudio)
	}
}

func discoverSweepVelaRows(vars map[string]string, body []byte) {
	discoverMatrixVelaRows(vars, body)
	delete(vars, "velaHomeRow")
	var response struct {
		Items []struct {
			ID, Key string
			Items   []struct {
				Kind         string
				ReceiptToken string
			}
		}
	}
	if json.Unmarshal(body, &response) != nil {
		return
	}
	for _, row := range response.Items {
		if row.Key != SweepVelaTitleRow || row.ID == "" {
			continue
		}
		for _, item := range row.Items {
			if item.Kind == "title" && item.ReceiptToken != "" {
				vars["velaHomeRow"] = url.PathEscape(row.ID)
				return
			}
		}
	}
}

func sweepVelaScratchSignIn() Step {
	step := *vela().SignIn
	step.Name = "sweep scratch sign-in"
	step.Body = strings.ReplaceAll(step.Body, "etherperf-vela-{username}", "etherperf-vela-{username}-scratch")
	step.Discover = discoverMatrixVelaScratchGrant
	return step
}

func sweepPlexHistoryDiscovery(movie core.RatingKey) Step {
	return Step{Name: "sweep Plex history", Path: "/status/sessions/history/all?type=1&metadataItemID=" + movie.String() + "&X-Plex-Container-Size=1",
		OwnerOnly: true, Discover: func(vars map[string]string, body []byte) {
			delete(vars, "plexHistory")
			discoverMatrixPlexField("Metadata", "historyKey", "plexHistory")(vars, body)
		}}
}

func sweepPlexHubDiscovery() Step {
	return Step{Name: "sweep movie hub handles", Path: "/hubs/sections/{movieSection}?count=12&includeMeta=1&excludeFields=summary&includeLibraryPlaylists=1",
		Discover: DiscoverStockedPlexHub}
}

// DiscoverStockedPlexHub follows the advertised Recently Added movie shelf.
// Both fixture sizes stock that shelf; arbitrary "more" rows may end at page one.
func DiscoverStockedPlexHub(vars map[string]string, body []byte) {
	var response struct {
		MediaContainer struct {
			Hub []struct {
				Key  string `json:"key"`
				ID   string `json:"hubIdentifier"`
				More bool   `json:"more"`
			}
		}
	}
	if json.Unmarshal(body, &response) != nil {
		return
	}
	for _, hub := range response.MediaContainer.Hub {
		if strings.HasPrefix(hub.ID, "movie.toprated.genre.") {
			setOnce(vars, "movieGenreHub", url.PathEscape(hub.ID))
		}
		id, _, _ := strings.Cut(hub.ID, "@")
		if id != "movie.recentlyadded."+vars["movieSection"] || !hub.More || !strings.HasPrefix(hub.Key, "/") {
			continue
		}
		link, err := url.Parse(hub.Key)
		if err != nil || link.Host != "" {
			continue
		}
		for _, page := range []struct{ variable, start string }{{"hubMore", "0"}, {"hubMoreP2", "24"}} {
			query := link.Query()
			query.Set("X-Plex-Container-Start", page.start)
			query.Set("X-Plex-Container-Size", "24")
			link.RawQuery = query.Encode()
			setOnce(vars, page.variable, link.String())
		}
	}
}

// Fixture-backed reads must exercise the populated route, including the
// second hub page. Leave ordinary sweep status and body checks in place.
func sweepFixtureContract(step Step) Step {
	switch {
	case step.Path == "{hubMore}" || step.Path == "{hubMoreP2}" ||
		strings.Contains(step.Path, "{studio}"):
		step.ExpectedStatus = http.StatusOK
		if sweepMethod(step) == http.MethodGet {
			step.Accept = func(body []byte) bool {
				var page struct {
					MediaContainer struct {
						Metadata []json.RawMessage
					}
				}
				return json.Unmarshal(body, &page) == nil && len(page.MediaContainer.Metadata) > 0
			}
		}
	case strings.Contains(step.Path, "{velaPageCollection}") ||
		strings.Contains(step.Path, "{velaHomeRow}") ||
		strings.Contains(step.Path, "{plexHistory}"):
		step.ExpectedStatus = http.StatusOK
	}
	return step
}

// Use the same producers as the client matrix, but run them immediately
// before each dependent sample on its restored worker.
func sweepClientFixtureSteps(request sweepRequest, vars map[string]string) []Step {
	path := request.step.Path
	switch request.key.Surface {
	case "plex":
		switch {
		case request.key.Method == http.MethodDelete && strings.Contains(path, "{plexHistory}"):
			delete(vars, "plexHistory")
			// The snapshot includes an owner history entry for this movie.
			// Every DELETE gets its own restored copy of the entry.
			return []Step{sweepPlexHistoryDiscovery(core.MovieKey(SweepAnchorMovie))}
		case strings.Contains(path, "{matrixPlexPlaylist"):
			delete(vars, "matrixPlexPlaylist")
			delete(vars, "matrixPlexPlaylistArt")
			delete(vars, "matrixPlexPlaylistItem")
			steps := sweepNamedFixtureSteps(request.client, "scratch playlist create")
			if strings.Contains(path, "{matrixPlexPlaylistItem}") {
				steps = append(steps, sweepNamedFixtureSteps(request.client, "scratch playlist item IDs")...)
			}
			return steps
		case strings.Contains(path, "{hubMore"), strings.Contains(path, "{movieGenreHub}"):
			delete(vars, "hubMore")
			delete(vars, "hubMoreP2")
			delete(vars, "movieGenreHub")
			discover := sweepPlexHubDiscovery()
			firstPaint := discover
			firstPaint.Name = "sweep prime movie hubs"
			firstPaint.Discover = nil
			return []Step{firstPaint, discover}
		}
	case "vela":
		if request.key.Method != http.MethodPost {
			break
		}
		switch path {
		case "/auth/device/approve":
			return sweepNamedFixtureSteps(request.client, "begin device login")
		case "/auth/device/poll":
			return sweepNamedFixtureSteps(request.client, "begin device login", "approve device login")
		case "/auth/quick-connect/approve":
			return sweepNamedFixtureSteps(request.client, "begin Quick Connect")
		case "/auth/quick-connect/poll":
			return sweepNamedFixtureSteps(request.client, "begin Quick Connect", "approve Quick Connect")
		case "/auth/refresh", "/auth/revoke":
			delete(vars, "velaScratchAccess")
			delete(vars, "velaScratchRefresh")
			return []Step{sweepVelaScratchSignIn()}
		}
	case "jellyfin", "emby":
		for _, method := range []string{http.MethodPost, http.MethodDelete} {
			variable := "matrixMB" + method
			if strings.Contains(path, "{"+variable+"}") {
				delete(vars, variable)
				return sweepNamedFixtureSteps(request.client, "fixture create viewer "+method)
			}
		}
		return sweepMediaBrowserPrerequisites(request, vars)
	}
	return nil
}

func sweepNamedFixtureSteps(client Client, names ...string) []Step {
	steps := make([]Step, 0, len(names))
	for _, name := range names {
		for _, step := range client.Steps {
			if step.Name == name {
				steps = append(steps, step)
				break
			}
		}
	}
	return steps
}

// MediaBrowser mutations are measured independently, on a freshly started
// worker. Recreate the prerequisites there and leave their work out of the
// measured request's trace.
func sweepMediaBrowserPrerequisites(request sweepRequest, vars map[string]string) []Step {
	if request.key.Surface != "jellyfin" && request.key.Surface != "emby" {
		return nil
	}
	path, _, _ := strings.Cut(request.step.Path, "?")
	switch path {
	case "/QuickConnect/Connect", "/QuickConnect/Authorize", "/Users/AuthenticateWithQuickConnect", "/Sessions/Logout":
		delete(vars, "quickConnectCode")
		delete(vars, "quickConnectSecret")
		steps := matrixMBQuickConnectSteps()
		switch path {
		case "/QuickConnect/Connect", "/QuickConnect/Authorize":
			if !strings.Contains(request.step.Path, "{quickConnect") {
				return nil // Other poll shapes use their own fixture.
			}
			return steps[:1]
		case "/Users/AuthenticateWithQuickConnect":
			return steps[:3]
		default:
			delete(vars, "mbQuickConnectToken")
			return steps[:4]
		}
	}
	action, sync := strings.CutPrefix(path, "/SyncPlay/")
	if !sync || request.key.Method != http.MethodPost {
		return nil
	}
	steps := matrixJellyfinPartySetup()
	switch action {
	case "New", "Ping":
		return nil
	case "Join":
		delete(vars, "mbParty")
		return steps
	case "Leave", "SetNewQueue", "SetIgnoreWait", "SetRepeatMode", "SetShuffleMode":
		return steps[:1]
	}
	position := "0"
	if action == "PreviousItem" {
		position = "1"
	}
	return append(steps[:1], Step{Name: "sweep SyncPlay queue", Method: http.MethodPost,
		Path: "/SyncPlay/SetNewQueue", Body: `{"PlayingQueue":["{movieId}","{episodeId}"],"PlayingItemPosition":` + position + `}`})
}

func sweepQuickConnect() Step {
	return Step{Name: "sweep Quick Connect", Method: http.MethodPost, Path: "/QuickConnect/Initiate",
		Discover: sweepDiscoverString("sweepQuickSecret", "Secret")}
}

func sweepPortalHeader(h http.Header, vars map[string]string) {
	h.Del("X-Ether-Admin-Token")
	h.Set("Authorization", "Bearer "+vars["token"])
}

func sweepOwnerHeader(h http.Header, vars map[string]string) {
	h.Del("X-Ether-Admin-Token")
	h.Set("Authorization", "Bearer "+vars["sweepOwner"])
}

func sweepPlexQueue(vars map[string]string) Step {
	return Step{Name: "sweep play queue", Method: http.MethodPost, Discover: func(values map[string]string, body []byte) {
		delete(values, "playQueueID")
		discoverPlayQueue(values, body)
	}, Path: "/playQueues?type=video&uri=" + url.QueryEscape("/library/metadata/"+vars["movieKey"])}
}

func sweepSpecialPath(key MatrixRouteKey) string {
	switch key.Pattern {
	case "/:/progress":
		return "/:/progress?key={movieKey}&identifier=com.plexapp.plugins.library&time=60000&state=paused"
	case "/:/rate":
		return "/:/rate?key={movieKey}&identifier=com.plexapp.plugins.library&rating=7"
	case "/:/scrobble":
		return "/:/scrobble?key={movieKey}&identifier=com.plexapp.plugins.library"
	case "/:/unscrobble":
		return "/:/unscrobble?key={movieKey}&identifier=com.plexapp.plugins.library"
	case "/hubs/items/{identifier}":
		return "/hubs/items/home.continue?X-Plex-Container-Start=0&X-Plex-Container-Size=24"
	case "/ether/api/discovery/overlays/canvas/{key}":
		return "/discovery/overlays/canvas/{consoleMovieKey}?userId={viewerId}"
	case "/ether/api/viewers/{id}/contact-info":
		return "/viewers/{sweepContactViewer}/contact-info"
	case "/playQueues/{pq}":
		return "/playQueues/{playQueueID}"
	case "/status/sessions/history/{history}":
		return "/status/sessions/history/{plexHistory}"
	case "/vela/v0/people/{id}":
		return "/people/{velaPerson}"
	case "/vela/v0/people/{id}/titles":
		return "/people/{velaPerson}/titles?libraryId={movieLibrary}&limit=24"
	case "/ether/api/outbound/connection":
		return "/outbound/connection?route=metadata&host=example.invalid"
	case "/vela/v0/calendar":
		return "/calendar?start=2026-11-28&end=2026-12-05&timezone=UTC"
	case "/vela/v0/libraries/{id}/jump":
		return "/libraries/{movieLibrary}/jump?sort=title&direction=asc"
	case "/vela/v0/collections/{id}/page":
		return "/collections/{velaPageCollection}/page?row={velaCollectionRow}"
	case "/vela/v0/rows/{id}":
		return "/rows/{velaHomeRow}?limit=24"
	}
	if key.Surface == "jellyfin" || key.Surface == "emby" {
		if key.Pattern == "/"+key.Surface+"/QuickConnect/Connect" {
			return "/QuickConnect/Connect?secret={sweepQuickSecret}"
		}
	}
	return ""
}
