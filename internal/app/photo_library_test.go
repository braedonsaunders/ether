package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/safety"
)

// photoFixture is a landscape JPEG, red on its left half and blue on its
// right. A non-zero orientation adds the EXIF note a turned phone writes.
func photoFixture(t *testing.T, width, height, orientation int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	draw.Draw(img, img.Bounds(), image.NewUniform(color.RGBA{B: 255, A: 255}), image.Point{}, draw.Src)
	draw.Draw(img, image.Rect(0, 0, width/2, height), image.NewUniform(color.RGBA{R: 255, A: 255}), image.Point{}, draw.Src)
	var out bytes.Buffer
	if err := jpeg.Encode(&out, img, nil); err != nil {
		t.Fatal(err)
	}
	data := out.Bytes()
	if orientation == 0 {
		return data
	}
	exif := append([]byte("Exif\x00\x00MM\x00\x2a\x00\x00\x00\x08\x00\x01\x01\x12\x00\x03\x00\x00\x00\x01\x00"), byte(orientation), 0, 0, 0, 0, 0, 0)
	segment := append([]byte{0xff, 0xd8, 0xff, 0xe1, 0, byte(len(exif) + 2)}, exif...)
	return append(segment, data[2:]...)
}

func TestPhotoLibraryAcrossClients(t *testing.T) {
	ctx := t.Context()
	a := setupTestAppConfigured(t, true, Options{fixtureDisableAvailability: true, fixtureEphemeralFrontendPorts: true}, func(cfg *config.Config) {
		cfg.Catalog.TMDBDisabled = true
		cfg.Frontends = map[string]config.Frontend{
			"plex":     {Enabled: true},
			"jellyfin": {Enabled: true, Settings: map[string]any{"port": float64(0), "discovery": false}},
			"emby":     {Enabled: true, Settings: map[string]any{"port": float64(0), "discovery": false}},
		}
	})
	const plexID = 740
	if err := a.users.SyncFriends(ctx, []plextv.Friend{{PlexID: plexID, Username: "photo-viewer", Token: homeVideoPlexToken, AllLibs: true}}); err != nil {
		t.Fatal(err)
	}
	viewer := a.users.ActivePlexUserByPlexID(plexID)
	downloads := true
	if err := a.safety.Put(ctx, viewer.ID, safety.Policy{AllowDownloads: &downloads}); err != nil {
		t.Fatal(err)
	}
	lib, err := a.libraries.Create(ctx, "Photos", core.TypePhoto, nil, "show", libraries.DefaultCataloguePresentations(core.TypePhoto), libraries.WithCatalogueSources([]string{}))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	beach, sideways := photoFixture(t, 2400, 1200, 0), photoFixture(t, 400, 200, 6)
	for name, data := range map[string][]byte{
		"Top.jpg": photoFixture(t, 300, 200, 0), "2023/Trip/Beach.jpg": beach, "2023/Trip/Sideways.jpg": sideways,
		"2023/Trip/clip.mp4": []byte("not listed"), "2023/notes.txt": []byte("ignored"),
	} {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	svc := a.localMediaService()
	root, err := svc.CreateRoot(ctx, lib.ID, dir)
	if err != nil {
		t.Fatal(err)
	}
	runner := localmedia.NewRunner(svc, localmedia.RunnerOptions{SettleAge: time.Nanosecond})
	for range 2 {
		if _, err := runner.ScanRoot(ctx, strconv.FormatInt(root.ID, 10)); err != nil {
			t.Fatal(err)
		}
	}
	a.frontends.control.Reconcile(a.frontends.ctx, a.cfg.Read())
	a.frontends.publishLibrarySections()

	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	headers := map[string]map[string]string{"plex": {
		"X-Plex-Token": homeVideoPlexToken, "X-Plex-Product": "Plex for iOS", "X-Plex-Platform": "iOS", "X-Plex-Client-Identifier": "photo-phone",
	}}
	for _, surface := range []string{"jellyfin", "emby"} {
		device := core.Device{ID: "photo-" + surface}
		token, err := grants.Issue(ctx, viewer.ID, nil, surface, device)
		if err != nil {
			t.Fatal(err)
		}
		headers[surface] = map[string]string{
			"Authorization": fmt.Sprintf(`MediaBrowser Client="Fixture", Device="TV", DeviceId=%q, Version="10.9.0", Token=%q`, device.ID, token),
		}
	}
	fetch := func(t *testing.T, surface, path string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
		r.Host, r.RemoteAddr = "localhost:32400", "127.0.0.1:40100"
		r.Header.Set("Accept", "application/json")
		for key, value := range headers[surface] {
			r.Header.Set(key, value)
		}
		w := httptest.NewRecorder()
		a.Handler().ServeHTTP(w, r)
		return w
	}
	get := func(t *testing.T, surface, path string, into any) {
		t.Helper()
		w := fetch(t, surface, path)
		if err := json.Unmarshal(w.Body.Bytes(), into); w.Code != http.StatusOK || err != nil {
			t.Fatalf("%s %s: HTTP %d, %v: %.1500s", surface, path, w.Code, err, w.Body)
		}
	}
	// picture decodes an image response and names the colours of its corners.
	picture := func(t *testing.T, surface, path string, width, height int, topLeft, bottomRight string) {
		t.Helper()
		w := fetch(t, surface, path)
		img, err := jpeg.Decode(bytes.NewReader(w.Body.Bytes()))
		if w.Code != http.StatusOK || err != nil {
			t.Errorf("%s %s: HTTP %d %s, %v", surface, path, w.Code, w.Header().Get("Content-Type"), err)
			return
		}
		b := img.Bounds()
		name := func(x, y int) string {
			if r, _, blue, _ := img.At(x, y).RGBA(); r > blue {
				return "red"
			}
			return "blue"
		}
		if got := name(2, 2) + "/" + name(b.Dx()-3, b.Dy()-3); b.Dx() != width || b.Dy() != height || got != topLeft+"/"+bottomRight {
			t.Errorf("%s %s is %dx%d %s, want %dx%d %s/%s", surface, path, b.Dx(), b.Dy(), got, width, height, topLeft, bottomRight)
		}
	}

	t.Run("plex", func(t *testing.T) {
		type item struct {
			RatingKey, Key, Type, Title, Thumb string
			Media                              []struct {
				Container string
				Part      []struct{ Key, Container string }
			}
		}
		type page struct {
			MediaContainer struct {
				Directory []struct{ Key, Type, Title string }
				Metadata  []item
			}
		}
		list := func(path string) []item {
			t.Helper()
			var doc page
			get(t, "plex", path, &doc)
			return doc.MediaContainer.Metadata
		}
		var sections page
		get(t, "plex", "/library/sections", &sections)
		section := fmt.Sprintf("/library/sections/%d", lib.ID)
		if !slices.Contains(sections.MediaContainer.Directory, struct{ Key, Type, Title string }{fmt.Sprint(lib.ID), "photo", "Photos"}) {
			t.Fatalf("no photo section: %+v", sections.MediaContainer.Directory)
		}
		names := func(items []item) (out []string) {
			for _, it := range items {
				out = append(out, it.Title)
				if it.Type != "photo" || it.Thumb == "" {
					t.Errorf("%s: type %q thumb %q, want a photo with artwork", it.Title, it.Type, it.Thumb)
				}
			}
			return out
		}
		top := list(section + "/all")
		if got := names(top); !slices.Equal(got, []string{"2023", "Top"}) {
			t.Fatalf("section lists %v", got)
		}
		year := list(top[0].Key)
		if got := names(year); !slices.Equal(got, []string{"Trip"}) {
			t.Fatalf("2023 lists %v", got)
		}
		trip := list(year[0].Key)
		if got := names(trip); !slices.Equal(got, []string{"Beach", "Sideways"}) {
			t.Fatalf("Trip lists %v", got)
		}
		for _, query := range []string{"/all?type=13", "/recentlyAdded", "/all?type=13&sort=addedAt:desc"} {
			if got := names(list(section + query)); len(got) != 3 || slices.Contains(got, "Trip") {
				t.Errorf("%s lists %v, want the three photos", query, got)
			}
		}
		detail := list("/library/metadata/" + trip[1].RatingKey)
		if len(detail) != 1 || len(detail[0].Media) != 1 || len(detail[0].Media[0].Part) != 1 {
			t.Fatalf("photo detail: %s", fetch(t, "plex", "/library/metadata/"+trip[1].RatingKey).Body)
		}
		part := detail[0].Media[0].Part[0].Key
		if w := fetch(t, "plex", part); w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), sideways) || w.Header().Get("Content-Type") != "image/jpeg" {
			t.Errorf("original: HTTP %d, %d bytes, %q", w.Code, w.Body.Len(), w.Header().Get("Content-Type"))
		}
		resized := func(source string, size int) string {
			return fmt.Sprintf("/photo/:/transcode?width=%d&height=%d&url=%s", size, size, url.QueryEscape(source))
		}
		picture(t, "plex", resized(trip[1].Thumb, 100), 50, 100, "red", "blue")
		picture(t, "plex", resized(part, 100), 50, 100, "red", "blue")
		picture(t, "plex", resized(trip[0].Thumb, 1920), 1920, 960, "red", "blue")
		picture(t, "plex", resized(top[0].Thumb, 200), 200, 100, "red", "blue")
	})

	for _, surface := range []string{"jellyfin", "emby"} {
		t.Run(surface, func(t *testing.T) {
			type item struct {
				ID, Name, Type, MediaType, CollectionType string
				IsFolder                                  bool
				ImageTags                                 map[string]string
			}
			list := func(path string) []item {
				t.Helper()
				var doc struct{ Items []item }
				get(t, surface, "/"+surface+path, &doc)
				return doc.Items
			}
			userID, err := ids.GUID(ids.User, viewer.ID)
			if err != nil {
				t.Fatal(err)
			}
			views := list("/Users/" + userID + "/Views")
			at := slices.IndexFunc(views, func(it item) bool { return it.Name == "Photos" })
			if at < 0 || views[at].CollectionType != "photos" {
				t.Fatalf("no photos view: %+v", views)
			}
			items := func(parent, query string) []item {
				return list("/Users/" + userID + "/Items?SortBy=SortName&ParentId=" + parent + query)
			}
			describe := func(items []item) (out []string) {
				for _, it := range items {
					out = append(out, it.Type+" "+it.Name)
					if it.ImageTags["Primary"] == "" || it.Type == "Photo" && it.MediaType != "Photo" {
						t.Errorf("%+v lacks artwork or its media type", it)
					}
				}
				return out
			}
			top := items(views[at].ID, "")
			if got := describe(top); !slices.Equal(got, []string{"Folder 2023", "Photo Top"}) {
				t.Fatalf("view lists %v", got)
			}
			trip := items(items(top[0].ID, "")[0].ID, "")
			if got := describe(trip); !slices.Equal(got, []string{"Photo Beach", "Photo Sideways"}) {
				t.Fatalf("Trip lists %v", got)
			}
			if got := describe(items(views[at].ID, "&Recursive=true&IncludeItemTypes=Photo")); len(got) != 3 {
				t.Errorf("all photos: %v", got)
			}
			if got := describe(items(views[at].ID, "&Recursive=true&IncludeItemTypes=Video")); len(got) != 0 {
				t.Errorf("photos answered a video request: %v", got)
			}
			picture(t, surface, "/"+surface+"/Items/"+trip[1].ID+"/Images/Primary?maxHeight=154", 77, 154, "red", "blue")
			picture(t, surface, "/"+surface+"/Items/"+trip[0].ID+"/Images/Primary", 1920, 960, "red", "blue")
			picture(t, surface, "/"+surface+"/Items/"+top[0].ID+"/Images/Primary?maxWidth=300", 300, 150, "red", "blue")
			if w := fetch(t, surface, "/"+surface+"/Items/"+trip[1].ID+"/Download"); w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), sideways) {
				t.Errorf("download: HTTP %d, %d bytes", w.Code, w.Body.Len())
			}
		})
	}

	if sessions := a.playback.Sessions(); len(sessions) != 0 {
		t.Errorf("looking at pictures started %d playback sessions", len(sessions))
	}

	// A later scan adds new pictures. A damaged one is listed with stand-in
	// artwork.
	if err := os.WriteFile(filepath.Join(dir, "New.png"), []byte("not a picture"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runner.ScanRoot(ctx, strconv.FormatInt(root.ID, 10)); err != nil {
		t.Fatal(err)
	}
	added, err := svc.ListRecentPersonal(ctx, lib.ID, 1)
	if err != nil || len(added) != 1 || added[0].Title != "New" {
		t.Fatalf("newest picture is %+v, %v", added, err)
	}
	if w := fetch(t, "plex", "/library/metadata/"+core.LocalKey(added[0].FileID).String()+"/thumb/1"); w.Code != http.StatusOK || w.Header().Get("Content-Type") != "image/jpeg" {
		t.Errorf("damaged picture: HTTP %d %s", w.Code, w.Header().Get("Content-Type"))
	}

	// Home videos keeps ignoring the pictures beside its recordings.
	videos, err := a.libraries.Create(ctx, "Home videos", core.TypeHomeVideo, nil, "show", libraries.DefaultCataloguePresentations(core.TypeHomeVideo), libraries.WithCatalogueSources([]string{}))
	if err != nil {
		t.Fatal(err)
	}
	videoDir := t.TempDir()
	for _, name := range []string{"Birthday.mp4", "Birthday.jpg", "IMG_0001.jpg"} {
		if err := os.WriteFile(filepath.Join(videoDir, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	videoRoot, err := svc.CreateRoot(ctx, videos.ID, videoDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runner.ScanRoot(ctx, strconv.FormatInt(videoRoot.ID, 10)); err != nil {
		t.Fatal(err)
	}
	if items, err := svc.ListRecentPersonal(ctx, videos.ID, 10); err != nil || len(items) != 1 || items[0].Title != "Birthday" || items[0].Photo() {
		t.Errorf("Home videos lists %+v, %v; want the one recording", items, err)
	}

	blocked := *viewer
	blocked.AllowedLibraries = []core.LibraryID{core.LibraryMovies}
	if err := a.users.UpdateUser(ctx, blocked); err != nil {
		t.Fatal(err)
	}
	if w := fetch(t, "plex", fmt.Sprintf("/library/sections/%d/all", lib.ID)); w.Code == http.StatusOK {
		t.Errorf("a viewer without the library reads it: %.500s", w.Body)
	}
}
