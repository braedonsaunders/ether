package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/plugins"
)

// A plugin's photo library opens in Plex: the photo as a picture, the video beside it as a video.
func TestPluginPhotosOpenInPlex(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	cfg, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err = cfg.Update(func(c *config.Config) error {
		c.SetupComplete = true
		c.Plex.Token = "test-owner"
		c.Transcode.FFmpegPath = "/not-installed/ffmpeg"
		c.Frontends = map[string]config.Frontend{"plex": {Enabled: true}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	a, err := New(ctx, Options{
		fixtureDisablePluginWriteChunkBudget: true,
		DataDir:                              dir,
		Logger:                               slog.New(slog.NewTextHandler(io.Discard, nil)),
		FixtureTranscoder:                    &operabilityTranscoder{max: 2},
		plextvHTTP:                           &http.Client{Transport: fakePlexTVTransport{}},
		diskUsage:                            func() (int64, int64, error) { return 1 << 40, 1 << 39, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	if err = a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}

	picture := makeTestPNG(t, 400, 300)
	video := bytes.Repeat([]byte("0123456789abcdef"), 64)
	copy(video[:12], []byte{0, 0, 0, 24, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm'})
	phone := append([]byte("\x00\x00\x00\x18ftypheic\x00\x00\x00\x00"), bytes.Repeat([]byte{7}, 200)...)
	const pluginID = "community.example.pictures"
	install := func(version, script string) {
		t.Helper()
		manifest := fmt.Sprintf(`{"id":%q,"version":%q,"name":"Pictures",
			"ether":{"protocol":1,"kind":"content","summary":"Photos and clips","runtime":{"kind":"hosted","entry":"dist/plugin.js"},
			"capabilities":["catalog_provider","kind_resolver"],"contributes":{"mediaKinds":[{
				"key":"picture","label":"Pictures","media":"photo","library":{"name":"Pictures"},
				"levels":[{"key":"album","label":"Album"},{"key":"photo","label":"Photo","playable":true},{"key":"clip","label":"Clip","parent":"album","media":"video","playable":true}],
				"present":{"plex":{"base":"photo"}},"sync":{"mode":"push"}}]}}}`, pluginID, version)
		preview, err := a.pluginsRT.mgr.PreviewInstall(ctx, plugins.Source{Kind: "studio", Manifest: []byte(manifest),
			Files: map[string][]byte{"dist/plugin.js": []byte(script)}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.pluginsRT.mgr.Install(ctx, preview, plugins.InstallOptions{AcceptAddedPermissions: true}); err != nil {
			t.Fatal(err)
		}
	}
	install("1.0.0", `function handle() { return {status: 200, body: {status: "ok"}}; }`)
	if _, err := a.pluginsRT.pluginitems.UpsertItems(ctx, pluginID, "picture", []core.KindItem{
		{ID: "a", Level: "album", Title: "Holiday"},
		{ID: "p", Level: "photo", ParentID: "a", Title: "Beach", Playable: true},
		{ID: "q", Level: "photo", ParentID: "a", Title: "Cat", Playable: true},
		{ID: "v", Level: "clip", ParentID: "a", Title: "Waves", Playable: true},
	}); err != nil {
		t.Fatal(err)
	}
	keys := map[string]core.RatingKey{}
	var library core.LibraryID
	for _, id := range []string{"a", "p", "q", "v"} {
		item, lib, err := a.pluginsRT.pluginitems.GetByExternal(ctx, pluginID, "picture", id)
		if err != nil {
			t.Fatal(err)
		}
		keys[id], library = item.Key, lib
	}
	lib, err := a.libraries.Get(ctx, library)
	if err != nil {
		t.Fatal(err)
	}
	a.pluginsRT.blobcache.BindPluginLibrary(pluginID, lib.Key)
	put := func(name string, data []byte) string {
		ref, err := a.pluginsRT.blobcache.Namespace(lib.Key, blobcache.Quota{MaxBytes: 1 << 20}).Put(ctx, name, bytes.NewReader(data), int64(len(data)))
		if err != nil {
			t.Fatal(err)
		}
		return string(ref)
	}
	pictureRef, phoneRef, videoRef := put("picture", picture), put("phone", phone), put("video", video)
	install("1.0.1", fmt.Sprintf(`function handle(req) {
		if (!req.path || req.path.indexOf("/resolve") < 0) return {status: 200, body: {status: "ok"}};
		if (req.body.item.id === "p") return {status: 200, body: {sources: [{id: "s", pattern: "range", mime: "image/png", size: %d, blobRef: %q}]}};
		if (req.body.item.id === "q") return {status: 200, body: {sources: [{id: "s", pattern: "range", mime: "application/octet-stream", size: %d, blobRef: %q}]}};
		return {status: 200, body: {sources: [{id: "s", pattern: "range", mime: "video/mp4", size: %d, blobRef: %q}]}};
	}`, len(picture), pictureRef, len(phone), phoneRef, len(video), videoRef))
	put("picture", picture)
	put("phone", phone)
	put("video", video)
	a.frontends.publishLibrarySections()

	call := func(method, target string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, target, nil)
		r.RemoteAddr = "192.0.2.20:1234"
		for k, v := range map[string]string{"X-Plex-Token": "test-owner", "X-Plex-Client-Identifier": "browser", "X-Plex-Product": "Plex Web", "X-Plex-Platform": "Chrome", "Accept": "application/json"} {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		a.Handler().ServeHTTP(w, r)
		return w
	}
	type item struct {
		RatingKey, Type string
		Media           []struct {
			Container, VideoCodec, AudioCodec string
			Duration                          int64
			Part                              []struct{ Key, Container string }
		}
	}
	var got struct {
		MediaContainer struct {
			MachineIdentifier               string
			PlayQueueSelectedMetadataItemID string
			Metadata                        []item
		}
	}
	read := func(method, target string) []item {
		t.Helper()
		got.MediaContainer.Metadata = nil
		w := call(method, target)
		if w.Code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", method, target, w.Code, w.Body)
		}
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		return got.MediaContainer.Metadata
	}
	names := func(items []item) string {
		var out []string
		for _, it := range items {
			for name, key := range keys {
				if key.String() == it.RatingKey {
					out = append(out, name+":"+it.Type)
				}
			}
		}
		return strings.Join(out, " ")
	}
	read("GET", "/identity")
	server := "server://" + got.MediaContainer.MachineIdentifier + "/com.plexapp.plugins.library"
	page := func(id string) string { return "/library/metadata/" + keys[id].String() }

	if both := names(read("GET", page("a")+"/children")); both != "p:photo q:photo v:clip" {
		t.Fatalf("the album lists %q, want its photos and its video", both)
	}
	// Before the plugin was asked for the file, nobody knows that it is a png.
	photo := read("GET", page("p"))[0]
	if m := photo.Media[0]; photo.Type != "photo" || m.Container != "jpeg" && m.Container != "png" || m.Part[0].Container != m.Container ||
		m.VideoCodec != "" || m.AudioCodec != "" || m.Duration != 0 {
		t.Fatalf("the photo is described as %+v, want a picture without codecs or a duration", photo)
	}
	part := photo.Media[0].Part[0].Key
	if w := call("GET", part); w.Code != http.StatusOK || w.Header().Get("Content-Type") != "image/png" || !bytes.Equal(w.Body.Bytes(), picture) {
		t.Fatalf("the photo's file: %d %q, %d bytes; want the picture", w.Code, w.Header().Get("Content-Type"), w.Body.Len())
	}
	w := call("GET", "/photo/:/transcode?width=200&height=150&url="+url.QueryEscape(part))
	if w.Code != http.StatusOK {
		t.Fatalf("the photo in the screen's size: %d %s", w.Code, w.Body)
	}
	if size, _, err := image.DecodeConfig(w.Body); err != nil || size.Width != 200 || size.Height != 150 {
		t.Fatalf("the photo in the screen's size: %+v %v, want 200 x 150", size, err)
	}
	// Ether can't redraw an iPhone's HEIC. The app gets the file, not an error.
	part = read("GET", page("q"))[0].Media[0].Part[0].Key
	w = call("GET", "/photo/:/transcode?width=200&height=150&format=jpeg&url="+url.QueryEscape(part))
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "image/heic" || !bytes.Equal(w.Body.Bytes(), phone) {
		t.Fatalf("the phone's photo in the screen's size: %d %q, %d bytes", w.Code, w.Header().Get("Content-Type"), w.Body.Len())
	}
	clip := read("GET", page("v"))[0]
	if w := call("GET", clip.Media[0].Part[0].Key); w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), video) {
		t.Fatalf("the video's file: %d, %d bytes; want the video", w.Code, w.Body.Len())
	}

	for _, kind := range []string{"photo", "video"} {
		for _, q := range []struct{ uri, start, want, first string }{
			{page("p"), "", "p:photo", "p"},
			{page("v"), "", "v:clip", "v"},
			{page("a"), "", "p:photo q:photo v:clip", "p"},
			{page("a") + "/children", "v", "p:photo q:photo v:clip", "v"},
			{fmt.Sprintf("/library/sections/%d/all", library), "v", "p:photo q:photo v:clip", "v"},
		} {
			target := "/playQueues?type=" + kind + "&uri=" + url.QueryEscape(server+q.uri)
			if q.start != "" {
				target += "&key=" + url.QueryEscape(page(q.start))
			}
			if in := names(read("POST", target)); in != q.want || got.MediaContainer.PlayQueueSelectedMetadataItemID != keys[q.first].String() {
				t.Errorf("a %s queue of %s started at %q holds %q from %s on, want %q from %s on", kind, q.uri, q.start, in,
					got.MediaContainer.PlayQueueSelectedMetadataItemID, q.want, keys[q.first])
			}
		}
	}
}
