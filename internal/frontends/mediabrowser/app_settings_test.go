package mediabrowser

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/appprefs"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

type fakeAppSettings struct {
	doc    appprefs.Document
	stored bool
	saves  int
	err    error // what a read answers
	pages  [][]int64
}

func (f *fakeAppSettings) AppSettings(context.Context, int64) (appprefs.Reply, error) {
	return appprefs.Reply{Settings: f.doc, Stored: f.stored}, f.err
}

func (f *fakeAppSettings) AppSettingsMany(_ context.Context, ids []int64) (map[int64]appprefs.Document, error) {
	f.pages = append(f.pages, ids)
	docs := map[int64]appprefs.Document{}
	for _, id := range ids {
		docs[id] = appprefs.Default()
	}
	if len(ids) > 0 {
		docs[ids[0]] = f.doc
	}
	return docs, f.err
}

func (f *fakeAppSettings) SaveAppSettings(_ context.Context, _ int64, change json.RawMessage) (appprefs.Reply, error) {
	next, err := appprefs.Patch(f.doc, change)
	if err != nil {
		return appprefs.Reply{}, err
	}
	f.doc, f.stored = next, true
	f.saves++
	return appprefs.Reply{Settings: next, Stored: true}, nil
}

func (f *fakeAppSettings) SaveFirstAppSettings(ctx context.Context, id int64, settings json.RawMessage) (appprefs.Reply, error) {
	if f.stored {
		return appprefs.Reply{Settings: f.doc, Stored: true}, nil
	}
	return f.SaveAppSettings(ctx, id, settings)
}

func TestUserShowsAppSettings(t *testing.T) {
	doc := appprefs.Default()
	doc.AutoplayNext = false
	doc.SkipIntro = "automatic"
	for _, protocol := range []frontend.Protocol{"jellyfin", "emby"} {
		t.Run(string(protocol), func(t *testing.T) {
			i := &instance{protocol: protocol, host: frontend.Host{AppSettings: &fakeAppSettings{doc: doc}}}
			v := &frontend.Viewer{ID: 1}
			user := i.userDTO(httptest.NewRequest("GET", "/", nil), v)
			if err := i.applyAppSettings(context.Background(), v, user); err != nil {
				t.Fatal(err)
			}
			cfg := user["Configuration"].(map[string]any)
			policy := user["Policy"].(map[string]any)
			if cfg["EnableNextEpisodeAutoPlay"] != false {
				t.Fatalf("EnableNextEpisodeAutoPlay = %#v", cfg["EnableNextEpisodeAutoPlay"])
			}
			if limit, _ := policy["RemoteClientBitrateLimit"].(int); limit != 0 {
				t.Fatalf("the settings limit the bitrate: %d", limit)
			}
			want := any(nil)
			if protocol == "emby" {
				want = "AutoSkip"
			}
			if cfg["IntroSkipMode"] != want {
				t.Fatalf("IntroSkipMode = %#v, want %#v", cfg["IntroSkipMode"], want)
			}
		})
	}
}

func TestSavedConfigurationChangesAppSettingsOnlyWhenDifferent(t *testing.T) {
	settings := &fakeAppSettings{doc: appprefs.Default()}
	i := &instance{protocol: "emby", host: frontend.Host{AppSettings: settings}}
	v := &frontend.Viewer{ID: 1}
	// A client echoing what it was served stores nothing.
	patch, err := parseUserConfiguration(map[string]any{"EnableNextEpisodeAutoPlay": true, "IntroSkipMode": "ShowButton"})
	if err != nil {
		t.Fatal(err)
	}
	if err := i.saveAppSettings(context.Background(), v, patch); err != nil || settings.saves != 0 || settings.stored {
		t.Fatalf("echo saved: err=%v saves=%d", err, settings.saves)
	}
	patch, err = parseUserConfiguration(map[string]any{"EnableNextEpisodeAutoPlay": false, "IntroSkipMode": "None"})
	if err != nil {
		t.Fatal(err)
	}
	if err := i.saveAppSettings(context.Background(), v, patch); err != nil || settings.saves != 1 {
		t.Fatalf("change: err=%v saves=%d", err, settings.saves)
	}
	if settings.doc.AutoplayNext || settings.doc.SkipIntro != "off" {
		t.Fatalf("saved = %+v", settings.doc)
	}
	// Unknown values are ignored rather than failing the whole save.
	patch, err = parseUserConfiguration(map[string]any{"EnableNextEpisodeAutoPlay": "yes", "IntroSkipMode": "Sometimes"})
	if err != nil || patch.hasApp() {
		t.Fatalf("lenient parse: %+v %v", patch, err)
	}
}

// Apps save the whole configuration they were answered. So the user at
// sign-in and the user asked for later both carry the viewer's own choices, and
// no user goes out, and no save is confirmed, when they can't be read.
func TestUserIsNotAnsweredWithoutTheViewersAppSettings(t *testing.T) {
	for _, protocol := range []frontend.Protocol{"jellyfin", "emby"} {
		t.Run(string(protocol), func(t *testing.T) {
			settings := &fakeAppSettings{doc: appprefs.Default()}
			settings.doc.AutoplayNext = false
			settings.doc.SkipIntro = "off"
			identity := frontendtest.Identity{
				SignInFunc:  func(context.Context, string, string, frontend.Device) (string, error) { return "grant", nil },
				ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return &frontend.Viewer{ID: 7}, nil },
			}
			inst, err := mount(context.Background(), frontend.Host{Identity: identity, AppSettings: settings}, "test", protocol)
			if err != nil {
				t.Fatal(err)
			}
			id, err := ids.GUID(ids.User, 7)
			if err != nil {
				t.Fatal(err)
			}
			do := func(method, path, body string) *httptest.ResponseRecorder {
				r := httptest.NewRequest(method, path, strings.NewReader(body))
				r.Header.Set("X-Emby-Token", "grant")
				w := httptest.NewRecorder()
				inst.Handler().ServeHTTP(w, r)
				return w
			}
			signIn := func() *httptest.ResponseRecorder {
				return do("POST", "/Users/AuthenticateByName", `{"Username":"user","Pw":"password"}`)
			}
			me := func() *httptest.ResponseRecorder { return do("GET", "/Users/Me", "") }
			check := func(name string, w *httptest.ResponseRecorder, user func([]byte) map[string]any) {
				t.Helper()
				if w.Code != 200 {
					t.Fatalf("%s = %d %s", name, w.Code, w.Body)
				}
				cfg, _ := user(w.Body.Bytes())["Configuration"].(map[string]any)
				if cfg["EnableNextEpisodeAutoPlay"] != false || protocol == "emby" && cfg["IntroSkipMode"] != "None" {
					t.Fatalf("%s answers %v, want the viewer's choices", name, cfg)
				}
			}
			check("sign-in", signIn(), func(raw []byte) map[string]any {
				var out struct{ User map[string]any }
				_ = json.Unmarshal(raw, &out)
				return out.User
			})
			check("own user", me(), func(raw []byte) map[string]any {
				var out map[string]any
				_ = json.Unmarshal(raw, &out)
				return out
			})

			settings.err = errors.New("the database does not answer")
			for name, w := range map[string]*httptest.ResponseRecorder{
				"sign-in": signIn(), "own user": me(),
				"save": do("POST", "/Users/"+id+"/Configuration", `{"EnableNextEpisodeAutoPlay":true}`),
			} {
				if w.Code != 503 {
					t.Errorf("%s = %d %s, want 503", name, w.Code, w.Body)
				}
			}
			if settings.saves != 0 {
				t.Errorf("saves = %d, want none", settings.saves)
			}
		})
	}
}

// What an app saves in the user's configuration comes back in the next user it
// asks for, also while the console shows none of it.
func TestAppSettingsSavedByAnAppComeBack(t *testing.T) {
	for _, protocol := range []frontend.Protocol{"jellyfin", "emby"} {
		t.Run(string(protocol), func(t *testing.T) {
			settings := &fakeAppSettings{doc: appprefs.Default()}
			identity := frontendtest.Identity{
				ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return &frontend.Viewer{ID: 7}, nil },
			}
			inst, err := mount(context.Background(), frontend.Host{Identity: identity, AppSettings: settings}, "test", protocol)
			if err != nil {
				t.Fatal(err)
			}
			id, err := ids.GUID(ids.User, 7)
			if err != nil {
				t.Fatal(err)
			}
			do := func(method, path, body string) *httptest.ResponseRecorder {
				r := httptest.NewRequest(method, path, strings.NewReader(body))
				r.Header.Set("X-Emby-Token", "grant")
				w := httptest.NewRecorder()
				inst.Handler().ServeHTTP(w, r)
				return w
			}
			for _, step := range []struct {
				autoplay bool
				intro    string
			}{{false, "None"}, {true, "AutoSkip"}, {false, "ShowButton"}} {
				change := map[string]any{"EnableNextEpisodeAutoPlay": step.autoplay}
				if protocol == "emby" {
					change["IntroSkipMode"] = step.intro
				}
				body, _ := json.Marshal(change)
				if w := do("POST", "/Users/"+id+"/Configuration", string(body)); w.Code != 204 {
					t.Fatalf("save %s = %d %s", body, w.Code, w.Body)
				}
				var me struct{ Configuration map[string]any }
				if w := do("GET", "/Users/Me", ""); w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &me) != nil {
					t.Fatalf("own user = %d %s", w.Code, w.Body)
				}
				for key, want := range change {
					if got := me.Configuration[key]; got != want {
						t.Errorf("after saving %s, %s = %v, want %v", body, key, got, want)
					}
				}
			}
		})
	}
}

// The owner's list reads the settings of the viewers on the page at once.
func TestUserListReadsAppSettingsOncePerPage(t *testing.T) {
	for _, protocol := range []frontend.Protocol{"jellyfin", "emby"} {
		t.Run(string(protocol), func(t *testing.T) {
			owner := &frontend.Viewer{ID: 1, Username: "owner", IsOwner: true}
			member := &frontend.Viewer{ID: 2, Username: "member"}
			settings := &fakeAppSettings{doc: appprefs.Default()}
			settings.doc.AutoplayNext = false
			inst, err := mount(t.Context(), frontend.Host{
				Identity:    &memAPIKeyIdentity{owner: owner, member: member},
				ViewerAdmin: newMemViewerAdmin(owner, member, nil),
				AppSettings: settings,
			}, "app-settings-list", protocol)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = inst.Close(context.Background()) })
			list := func() (*httptest.ResponseRecorder, []struct {
				ID            string
				Configuration struct{ EnableNextEpisodeAutoPlay bool }
			}) {
				r := httptest.NewRequest("GET", "/Users", nil)
				r.Header.Set("X-Emby-Token", "owner-grant")
				w := httptest.NewRecorder()
				inst.Handler().ServeHTTP(w, r)
				var users []struct {
					ID            string
					Configuration struct{ EnableNextEpisodeAutoPlay bool }
				}
				_ = json.Unmarshal(w.Body.Bytes(), &users)
				return w, users
			}
			w, users := list()
			if w.Code != 200 || len(users) != 2 || len(settings.pages) != 1 || len(settings.pages[0]) != 2 {
				t.Fatalf("list = %d %s, read pages %v, want one with both viewers", w.Code, w.Body, settings.pages)
			}
			for _, u := range users {
				id, err := ids.ParseGUID(ids.User, u.ID)
				if err != nil || u.Configuration.EnableNextEpisodeAutoPlay != (id != settings.pages[0][0]) {
					t.Errorf("viewer %d (%v) has another viewer's autoplay: %+v", id, err, u.Configuration)
				}
			}
			settings.err = errors.New("the database does not answer")
			if w, _ := list(); w.Code < 500 {
				t.Errorf("list without the settings = %d %s", w.Code, w.Body)
			}
		})
	}
}

func TestEmbyIntroSkipModeRoundTrips(t *testing.T) {
	for _, mode := range appprefs.SkipModes {
		if got := appSkipMode(embyIntroSkipMode(mode)); got != mode {
			t.Errorf("%s -> %s -> %s", mode, embyIntroSkipMode(mode), got)
		}
	}
}
