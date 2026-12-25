package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/compactids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/safety"
)

// startMedia has a release for every film and episode it is asked for.
type startMedia struct{ *localClientsRemoteMedia }

func (startMedia) Search(_ context.Context, q core.SearchRequest) ([]core.Release, error) {
	id := fmt.Sprintf("%d-%d-%d", q.IDs.TMDB, q.Season, q.Episode)
	var seasons, episodes []int
	name := strings.ReplaceAll(q.Title, " ", ".")
	if q.Type == core.TypeMovie {
		name += "." + strconv.Itoa(q.Year)
	} else {
		name += fmt.Sprintf(".S%02dE%02d", q.Season, q.Episode)
		seasons, episodes = []int{q.Season}, []int{q.Episode}
	}
	return []core.Release{{
		ID: id, GUID: id, Indexer: "remote fixture", Name: name + ".720p.WEB-DL.H264.AAC", Size: 8 << 20, TitleIDs: core.IDs{TMDB: q.IDs.TMDB},
		Info: core.ReleaseInfo{Title: q.Title, Year: q.Year, Seasons: seasons, Episodes: episodes, Height: 720, Source: core.SourceWEBDL, VideoCodec: "h264", AudioCodec: "aac", Container: "mp4"},
	}}, nil
}
func (startMedia) FetchNZB(context.Context, core.Release) ([]byte, error) { return []byte("nzb"), nil }
func (startMedia) Open(_ context.Context, id string, _ []byte) (core.MediaSource, error) {
	return &operabilitySource{id: id, body: bytes.Repeat([]byte("0123456789abcdef"), 1<<19)}, nil
}

type startWorld struct {
	*App
	t      *testing.T
	server *httptest.Server
	viewer *core.User
	tokens map[string]string
	silo   map[core.RatingKey]string // the file of a title, as its page gave it
	siloID string
	asked  int
}

func newStartWorld(t *testing.T) *startWorld {
	t.Helper()
	ctx := t.Context()
	dir := t.TempDir()
	cfg, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Update(func(c *config.Config) error {
		c.SetupComplete = true
		c.Plex.Token = "test-owner"
		c.Server.MaxStreams, c.Server.DefaultStreamLimit = 64, 64
		c.Downloads.Enabled, c.Downloads.AllowFriends = true, true
		c.Transcode.FFmpegPath, c.Transcode.FFprobePath = "/not-installed/ffmpeg", "/not-installed/ffprobe"
		c.Frontends = map[string]config.Frontend{"plex": {Enabled: true}, "vela": {Enabled: true}, "stremio": {Enabled: true}, "xtream": {Enabled: true}}
		for _, id := range []string{"jellyfin", "emby", "silo"} {
			c.Frontends[id] = config.Frontend{Enabled: true, Settings: map[string]any{"port": float64(0), "discovery": false}}
		}
		for i := range c.Quality.Profiles {
			c.Quality.Profiles[i].MinSizeMBPerMin, c.Quality.Profiles[i].MaxSizeMBPerMin = 0, 0
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	a, err := New(ctx, Options{
		DataDir: dir, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), FixtureMedia: startMedia{newLocalClientsRemoteMedia()},
		FixtureTranscoder: &operabilityTranscoder{max: 64}, plextvHTTP: &http.Client{Transport: fakePlexTVTransport{}},
		diskUsage: func() (int64, int64, error) { return 1 << 40, 1 << 39, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	id, err := local.CreateViewer(ctx, "viewer", "password-1234")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	w := &startWorld{App: a, t: t, tokens: map[string]string{}, silo: map[core.RatingKey]string{}}
	if w.viewer, err = a.users.ActiveUser(ctx, id); err != nil {
		t.Fatal(err)
	}
	w.server = httptest.NewServer(a.Handler())
	t.Cleanup(w.server.Close)
	a.frontends.start(ctx, w.server.Listener.Addr())
	t.Cleanup(a.frontends.stop)
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, surface := range []string{"vela", "jellyfin", "silo", "stremio", "xtream"} {
		device := core.Device{ID: "dev-" + surface}
		if w.tokens[surface], err = grants.Issue(ctx, id, nil, surface, device); err != nil {
			t.Fatal(err)
		}
		if surface == "vela" {
			if _, err := grants.IssueRefresh(ctx, "vela", w.tokens[surface], device); err != nil {
				t.Fatal(err)
			}
		}
	}
	return w
}

func startIMDb(key core.RatingKey) string { return fmt.Sprintf("tt%07d", key.TMDB()) }

func (w *startWorld) title(key core.RatingKey, name, genre string) {
	w.t.Helper()
	x := core.Title{Key: key, Title: name, Year: 2001, Released: time.Date(2001, 2, 3, 0, 0, 0, 0, time.UTC), Runtime: 90 * time.Minute, Genres: []string{genre}, Language: "en"}
	x.HomeReleased, x.HomeReleaseChecked = x.Released, true
	switch key.Kind() {
	case core.KindMovie:
		x.Type, x.IDs = core.TypeMovie, core.IDs{TMDB: key.TMDB(), IMDB: startIMDb(key)}
	case core.KindShow:
		x.Type, x.IDs = core.TypeShow, core.IDs{TMDB: key.TMDB(), IMDB: startIMDb(key)}
	case core.KindEpisode:
		x.Type, x.ShowKey, x.ShowTitle, x.Genres = core.TypeEpisode, core.ShowKey(key.TMDB()), "Show "+genre, nil
		x.Season, x.Episode = key.Season(), key.Episode()
	}
	if err := w.catalog.UpsertTitle(w.t.Context(), x, true); err != nil {
		w.t.Fatal(err)
	}
}

func (w *startWorld) call(method, path, body string, headers map[string]string) (int, string) {
	w.t.Helper()
	if !strings.HasPrefix(path, "http") {
		path = w.server.URL + path
	}
	req, err := http.NewRequestWithContext(w.t.Context(), method, path, strings.NewReader(body))
	if err != nil {
		w.t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	client := &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		w.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		w.t.Fatal(err)
	}
	return res.StatusCode, string(data)
}

func (w *startWorld) vela() map[string]string {
	return map[string]string{"Authorization": "Bearer " + w.tokens["vela"], "X-Vela-Device-Id": "dev-vela"}
}

const startClient = `{"device":{"id":"dev-vela"},"maxWidth":1920,"maxHeight":1080,"hls":true,"containers":["mp4"],"videoCodecs":["h264"],"audioCodecs":["aac"]}`

func (w *startWorld) velaPlay(key core.RatingKey, more string) (int, string) {
	w.asked++
	return w.call(http.MethodPost, "/vela/v0/playback", fmt.Sprintf(`{"idempotencyKey":"start-%d","titleId":%q,"client":%s%s}`, w.asked, ids.RatingKeyGUID(key), startClient, more), w.vela())
}

func (w *startWorld) siloHeaders() map[string]string {
	return map[string]string{"Authorization": "Bearer " + w.tokens["silo"], "X-Silo-Device-Id": "dev-silo", "X-Silo-Client": "tv"}
}

// siloPage reads a title's page, which names the file that Silo starts.
func (w *startWorld) siloPage(key core.RatingKey) {
	w.t.Helper()
	if w.siloID == "" {
		_, body := w.call(http.MethodGet, "/silo/api/v2/playback/capabilities", "", w.siloHeaders())
		var info struct {
			InstallationID string `json:"installation_id"`
		}
		if err := json.Unmarshal([]byte(body), &info); err != nil || info.InstallationID == "" {
			w.t.Fatalf("Silo capabilities: %s", body)
		}
		w.siloID = info.InstallationID
	}
	code, body := w.call(http.MethodGet, "/silo/api/v2/watch/"+ids.RatingKeyGUID(key), "", w.siloHeaders())
	var page struct {
		Versions []struct {
			FileID string `json:"file_id"`
		} `json:"versions"`
	}
	if err := json.Unmarshal([]byte(body), &page); err != nil || len(page.Versions) == 0 {
		w.t.Fatalf("Silo page of %d: %d %s", key, code, body)
	}
	w.silo[key] = page.Versions[0].FileID
}

func (w *startWorld) stremio(key core.RatingKey, id string, headers map[string]string) (int, string) {
	kind := "movie"
	if key.Kind() == core.KindEpisode {
		kind = "series"
	}
	return w.call(http.MethodGet, "/stremio/"+w.tokens["stremio"]+"/stream/"+kind+"/"+id+".json", "", headers)
}

// disc opens the menu of a disc and answers what it ended in.
func (w *startWorld) disc(key core.RatingKey) (int, string) {
	w.t.Helper()
	w.asked++
	code, body := w.call(http.MethodPost, "/vela/v0/disc-sessions", fmt.Sprintf(`{"idempotencyKey":"disc-%d","titleId":%q,"start":"topMenu","viewport":{"width":1280,"height":720},"pointer":false}`, w.asked, ids.RatingKeyGUID(key)), w.vela())
	for code == http.StatusOK {
		var now struct {
			ID       string `json:"id"`
			Revision int64  `json:"revision"`
			State    struct {
				Preparing bool `json:"preparing"`
			} `json:"state"`
		}
		if err := json.Unmarshal([]byte(body), &now); err != nil {
			w.t.Fatal(err)
		}
		if !now.State.Preparing {
			body = strings.ReplaceAll(body, now.ID, "SESSION")
			break
		}
		code, body = w.call(http.MethodGet, fmt.Sprintf("/vela/v0/disc-sessions/%s/state?after=%d", now.ID, now.Revision), "", w.vela())
	}
	return code, body
}

func (w *startWorld) siloPlay(key core.RatingKey) (int, string) {
	w.asked++
	return w.call(http.MethodPost, "/silo/api/v2/playback/start", fmt.Sprintf(`{"protocol_version":3,"file_id":%q,"profile_id":"%d","installation_id":%q,"playback_attempt_id":"start-%d","client_capabilities":{"codecs_video":["h264"],"codecs_audio":["aac"],"containers":["mp4"]}}`,
		w.silo[key], w.viewer.ID, w.siloID, w.asked), w.siloHeaders())
}

func (w *startWorld) jellyfinHeaders() map[string]string {
	return map[string]string{"Authorization": `MediaBrowser Client="Web", Device="Browser", DeviceId="dev-jellyfin", Version="1.0", Token="` + w.tokens["jellyfin"] + `"`}
}

func (w *startWorld) jellyfin(key core.RatingKey) (int, string) {
	return w.call(http.MethodPost, "/jellyfin/Items/"+ids.RatingKeyGUID(key)+"/PlaybackInfo", `{"DeviceProfile":{"DirectPlayProfiles":[{"Type":"Video","Container":"mp4","VideoCodec":"h264","AudioCodec":"aac"}]}}`, w.jellyfinHeaders())
}

// plex presses Play as the server's owner.
func (w *startWorld) plex(key core.RatingKey) (int, string) {
	w.asked++
	return w.call(http.MethodGet, fmt.Sprintf("/video/:/transcode/universal/decision?path=/library/metadata/%s&session=start-%d&directPlay=1&directStream=1", key, w.asked), "",
		map[string]string{"X-Plex-Token": "test-owner", "X-Plex-Client-Identifier": "dev-plex-" + strconv.Itoa(w.asked), "X-Plex-Product": "Plex Web", "Accept": "application/json"})
}

func (w *startWorld) velaDownload(key core.RatingKey) (int, string) {
	w.asked++
	client := strings.TrimSuffix(startClient, "}") + `,"originalPlayback":{"version":1,"range":true,"demuxContainers":["mp4"],"videoDecoders":["h264"],"audioDecoders":["aac"]}}`
	return w.call(http.MethodPost, "/vela/v0/titles/"+ids.RatingKeyGUID(key)+"/download", fmt.Sprintf(`{"idempotencyKey":"copy-%d","client":%s}`, w.asked, client), w.vela())
}

func (w *startWorld) jellyfinDownload(key core.RatingKey) (int, string) {
	headers := w.jellyfinHeaders()
	headers["Range"] = "bytes=0-9"
	return w.call(http.MethodGet, "/jellyfin/Items/"+ids.RatingKeyGUID(key)+"/Download", "", headers)
}

func (w *startWorld) xtream(key core.RatingKey) (int, string) {
	w.t.Helper()
	compact, err := compactids.New(w.db)
	if err != nil {
		w.t.Fatal(err)
	}
	n, err := compact.Compact(w.t.Context(), "xtream", "item", strconv.FormatInt(int64(key), 10))
	if err != nil {
		w.t.Fatal(err)
	}
	kind := "movie"
	if key.Kind() == core.KindEpisode {
		kind = "series"
	}
	return w.call(http.MethodGet, fmt.Sprintf("/xtream/%s/%s/%s/%d.mp4", kind, frontend.XtreamUsername(w.tokens["xtream"]), w.tokens["xtream"], n), "", map[string]string{"Range": "bytes=0-9"})
}

// link asks Stremio for the address of a title and does not open it.
func (w *startWorld) link(key core.RatingKey) string {
	w.t.Helper()
	code, body := w.stremio(key, "ether:"+key.String(), nil)
	var answer struct {
		Streams []struct {
			URL string `json:"url"`
		} `json:"streams"`
	}
	if err := json.Unmarshal([]byte(body), &answer); err != nil || len(answer.Streams) == 0 {
		w.t.Fatalf("Stremio's link for %d: %d %s", key, code, body)
	}
	return answer.Streams[0].URL
}

func (w *startWorld) blockGenre(genre string) {
	w.t.Helper()
	if err := w.safety.Put(w.t.Context(), w.viewer.ID, safety.Policy{BlockedGenres: []string{genre}}); err != nil {
		w.t.Fatal(err)
	}
}

func hideGenre(media, genre string) core.LibraryExclusion {
	value, _ := json.Marshal([]string{genre})
	return core.LibraryExclusion{Action: "hide", MediaType: media, Match: "all", Rules: []core.CollectionRule{{Field: "genre", Op: "in", Value: value}}}
}

// hide hides horror by the catalogue's rules, of the server or of the viewer.
func (w *startWorld) hide(whose string) {
	w.t.Helper()
	films, shows := hideGenre("movie", "Horror"), hideGenre("show", "Horror")
	var err error
	if whose == "the server's" {
		err = w.catalog.SetLibraryPolicies(w.t.Context(), catalog.LibraryPolicies{MovieRules: []core.LibraryExclusion{films}, ShowRules: []core.LibraryExclusion{shows}})
	} else {
		err = w.catalog.PutViewerRules(w.t.Context(), w.viewer.ID, catalog.ViewerRules{Mode: "custom", VisibilityDefault: "show", Exclusions: []core.LibraryExclusion{films, shows}})
	}
	if err != nil {
		w.t.Fatal(err)
	}
}

// Every way to start a title asks for the rules of the catalogue, the server's and the
// viewer's own. The answer for a title that they hide is the one for a title that the
// viewer may not have at all, so it does not say that there is one.
func TestStartingAsksForTheRules(t *testing.T) {
	for _, whose := range []string{"the server's", "the viewer's"} {
		t.Run(whose, func(t *testing.T) {
			w := newStartWorld(t)
			hidden, blocked, fine := core.MovieKey(9101), core.MovieKey(9102), core.MovieKey(9103)
			w.title(hidden, "Night House", "Horror")
			w.title(blocked, "Dust Road", "Western")
			w.title(fine, "Quiet Year", "Drama")
			hiddenEpisode, blockedEpisode, fineEpisode := core.EpisodeKey(9201, 1, 1), core.EpisodeKey(9202, 1, 1), core.EpisodeKey(9203, 1, 1)
			for episode, genre := range map[core.RatingKey]string{hiddenEpisode: "Horror", blockedEpisode: "Western", fineEpisode: "Drama"} {
				w.title(core.ShowKey(episode.TMDB()), "Show "+genre, genre)
				w.title(episode, "Pilot "+genre, "")
			}
			links := map[core.RatingKey]string{}
			for _, key := range []core.RatingKey{hidden, blocked, fine, hiddenEpisode, blockedEpisode, fineEpisode} {
				links[key] = w.link(key)
				w.siloPage(key)
			}
			w.hide(whose)
			w.blockGenre("Western")
			if whose == "the server's" {
				for _, of := range [][2]core.RatingKey{{hidden, fine}, {hiddenEpisode, fineEpisode}} {
					code, body := w.plex(of[0])
					fineCode, fineBody := w.plex(of[1])
					if strings.Contains(body, `"Part"`) || fineCode != http.StatusOK || !strings.Contains(fineBody, `"Part"`) {
						t.Errorf("Plex, %d: %d %.200s, and %d: %d %.200s", of[0], code, body, of[1], fineCode, fineBody)
					}
				}
			}
			for _, by := range []struct {
				name  string
				start func(core.RatingKey) (int, string)
				films bool // has no episodes
			}{
				{"Vela", func(key core.RatingKey) (int, string) { return w.velaPlay(key, "") }, false},
				{"Vela, the next one", func(key core.RatingKey) (int, string) { return w.velaPlay(key, `,"queued":true`) }, false},
				{"Vela, the menu of a disc", w.disc, false},
				{"Silo", w.siloPlay, false},
				{"Stremio, by TMDB", func(key core.RatingKey) (int, string) { return w.stremio(key, fmt.Sprintf("tmdb:%d", key.TMDB()), nil) }, true},
				{"Stremio, by IMDb", func(key core.RatingKey) (int, string) {
					id := startIMDb(key)
					if key.Kind() == core.KindEpisode {
						id += fmt.Sprintf(":%d:%d", key.Season(), key.Episode())
					}
					return w.stremio(key, id, nil)
				}, false},
				{"Stremio, by Ether's own id", func(key core.RatingKey) (int, string) { return w.stremio(key, "ether:"+key.String(), nil) }, false},
				{"Stremio in a browser", func(key core.RatingKey) (int, string) {
					return w.stremio(key, "ether:"+key.String(), map[string]string{"Origin": "https://web.stremio.com"})
				}, false},
				{"a link from before", func(key core.RatingKey) (int, string) {
					return w.call(http.MethodGet, links[key], "", map[string]string{"Range": "bytes=0-9"})
				}, false},
				{"Jellyfin", w.jellyfin, false},
				{"Xtream", w.xtream, false},
				{"a copy for Vela", w.velaDownload, false},
				{"a copy for Jellyfin", w.jellyfinDownload, false},
			} {
				for _, of := range [][3]core.RatingKey{{hidden, blocked, fine}, {hiddenEpisode, blockedEpisode, fineEpisode}} {
					if by.films && of[0].Kind() == core.KindEpisode {
						continue
					}
					code, body := by.start(of[0])
					wantCode, wantBody := by.start(of[1])
					if code != wantCode || w.plain(body, of[0]) != w.plain(wantBody, of[1]) || code < 400 {
						t.Errorf("%s, %d: %d %.200s, want as for a blocked one: %d %.200s", by.name, of[0], code, body, wantCode, wantBody)
					}
					// None of them is a disc, so there the ordinary one says that.
					if fineCode, fineBody := by.start(of[2]); by.name == "Vela, the menu of a disc" && (fineCode == http.StatusNotFound || fineBody == wantBody) || by.name != "Vela, the menu of a disc" && fineCode >= 400 {
						t.Errorf("%s, %d: %d %.200s", by.name, of[2], fineCode, fineBody)
					}
				}
			}
		})
	}
}

// The rules are asked at the start alone: a film or an episode that plays when they change
// plays on, and its place is kept. The next episode is a start.
func TestRulesLeaveWhatPlays(t *testing.T) {
	w := newStartWorld(t)
	first, second, linked := core.EpisodeKey(9201, 1, 1), core.EpisodeKey(9201, 1, 2), core.MovieKey(9101)
	w.title(core.ShowKey(9201), "Show Horror", "Horror")
	w.title(first, "First", "")
	w.title(second, "Second", "")
	w.title(linked, "Night House", "Horror")
	code, body := w.velaPlay(first, "")
	var play struct {
		SessionID        string `json:"sessionId"`
		SelectedPathID   string `json:"selectedPathId"`
		SourceGeneration int    `json:"sourceGeneration"`
		SeekGeneration   int    `json:"seekGeneration"`
		Paths            []struct {
			URL string `json:"url"`
		} `json:"paths"`
	}
	if err := json.Unmarshal([]byte(body), &play); err != nil || code != http.StatusOK || len(play.Paths) == 0 || play.SessionID == "" {
		t.Fatalf("the first episode: %d %s", code, body)
	}
	link := w.link(linked)
	bytes := map[string]string{"Range": "bytes=0-9"}
	more := func(when string) {
		t.Helper()
		if code, body := w.call(http.MethodGet, play.Paths[0].URL, "", bytes); code != http.StatusPartialContent {
			t.Errorf("%s: more of the episode: %d %.200s", when, code, body)
		}
		if code, body := w.call(http.MethodGet, link, "", bytes); code != http.StatusPartialContent {
			t.Errorf("%s: more of the film: %d %.200s", when, code, body)
		}
	}
	more("before")
	w.hide("the viewer's")
	more("after")
	if code, body := w.call(http.MethodPost, "/vela/v0/sessions/"+play.SessionID+"/observations", fmt.Sprintf(`{"idempotencyKey":"place","sourceGeneration":%d,"seekGeneration":%d,"sequence":1,"positionSeconds":60,"state":"playing","selectedPathId":%q}`,
		play.SourceGeneration, play.SeekGeneration, play.SelectedPathID), w.vela()); code >= 400 {
		t.Errorf("its place: %d %s", code, body)
	}
	if code, body := w.velaPlay(second, `,"queued":true`); code != http.StatusNotFound {
		t.Errorf("the next episode: %d %.200s", code, body)
	}
}

// plain is an answer without what names its title or the request.
func (w *startWorld) plain(body string, key core.RatingKey) string {
	var doc map[string]any
	if json.Unmarshal([]byte(body), &doc) == nil {
		for _, id := range []string{"requestId", "request_id", "instance", "traceId"} {
			delete(doc, id)
		}
		if raw, err := json.Marshal(doc); err == nil {
			body = string(raw)
		}
	}
	return strings.NewReplacer(ids.RatingKeyGUID(key), "ID", key.String(), "ID").Replace(body)
}
