package mediabrowser

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

type authenticatedLazyStub struct {
	lazyStub
	plans []frontend.PlanRequest
}

func (s *authenticatedLazyStub) ServeAuthenticated(w http.ResponseWriter, r *http.Request, credential string, req frontend.PlanRequest) {
	if credential != "account-secret" || r.Header.Get("Range") != "bytes=0-5" {
		http.Error(w, "denied", 401)
		return
	}
	s.plans = append(s.plans, req)
	w.WriteHeader(http.StatusPartialContent)
	_, _ = w.Write([]byte("abcdef"))
}

func TestStaticAliasWithoutSessionUsesAuthenticatedLazyBroker(t *testing.T) {
	viewer := &frontend.Viewer{ID: 1}
	handle := "4e0f0a56-014b-4883-89b7-e9465f03462e"
	identity := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}
	for _, tc := range []struct {
		name  string
		front frontend.Frontend
	}{{"jellyfin", Jellyfin{MachineID: "test"}}, {"emby", Emby{MachineID: "test"}}} {
		lazy := &authenticatedLazyStub{}
		inst, err := tc.front.Mount(context.Background(), frontend.Host{Identity: identity, Sessions: frontendtest.Sessions{}, Capabilities: frontendtest.Capabilities{}, VersionHandles: &testVersionHandles{item: 5, handle: handle}, LazyStreams: lazy})
		if err != nil {
			t.Fatal(err)
		}
		for _, source := range []string{ids.RatingKeyGUID(5), handle} {
			r := httptest.NewRequest("GET", "/Videos/"+ids.RatingKeyGUID(5)+"/stream?static=true&MediaSourceId="+source, nil)
			r.Header.Set("Authorization", `MediaBrowser Token="account-secret", DeviceId="device"`)
			r.Header.Set("Range", "bytes=0-5")
			w := httptest.NewRecorder()
			inst.Handler().ServeHTTP(w, r)
			if w.Code != 206 || w.Body.String() != "abcdef" {
				t.Fatal(tc.name, w.Code, w.Body.String())
			}
			plan := lazy.plans[len(lazy.plans)-1]
			if plan.Viewer != viewer || plan.Item != 5 || plan.Device.ID != "device" || plan.Protocol != frontend.Protocol(tc.name) || !plan.Intent.Options.DirectPlay || !plan.Intent.Options.DirectStream || (source == handle && (!plan.Intent.ExactVersion || plan.Version != handle)) || (source != handle && (plan.Intent.ExactVersion || plan.Version != "")) {
				t.Fatal(plan)
			}
		}
	}
}

func TestStaticAliasBindsDetailSourceRevision(t *testing.T) {
	const handle = "82b0c3fc-7616-46da-8528-fc26ec5cb4ab"
	viewer := &frontend.Viewer{ID: 1}
	identity := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}
	for _, tc := range []struct {
		name  string
		front frontend.Frontend
	}{{"jellyfin", Jellyfin{MachineID: "test"}}, {"emby", Emby{MachineID: "test"}}} {
		lazy := &authenticatedLazyStub{}
		planner := &detailPlannerStub{embeddedSessions: frontendtest.Sessions{}}
		inst, err := tc.front.Mount(context.Background(), frontend.Host{Identity: identity, Sessions: planner, Capabilities: frontendtest.Capabilities{}, LazyStreams: lazy})
		if err != nil {
			t.Fatal(err)
		}
		for _, device := range []string{"device", "other"} {
			r := httptest.NewRequest("GET", "/Videos/"+ids.RatingKeyGUID(5)+"/stream?static=true&MediaSourceId="+handle, nil)
			r.Header.Set("Authorization", `MediaBrowser Token="account-secret", DeviceId="`+device+`"`)
			r.Header.Set("Range", "bytes=0-5")
			w := httptest.NewRecorder()
			inst.Handler().ServeHTTP(w, r)
			if device == "other" {
				if w.Code != http.StatusNotFound || len(lazy.plans) != 1 {
					t.Fatal(tc.name, w.Code)
				}
				continue
			}
			if w.Code != http.StatusPartialContent || len(lazy.plans) != 1 {
				t.Fatal(tc.name, w.Code, w.Body.String())
			}
			plan := lazy.plans[0]
			if plan.DetailSource != handle || plan.ExpectedSourceETag != "source-revision" || plan.Item != 5 || plan.Version != "" || plan.Intent.ExactVersion {
				t.Fatal(tc.name, plan)
			}
		}
	}
}

func TestStaticAliasChecksDetailSessionBinding(t *testing.T) {
	const handle = "82b0c3fc-7616-46da-8528-fc26ec5cb4ab"
	viewer := &frontend.Viewer{ID: 1}
	identity := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}
	for _, tc := range []struct {
		name  string
		front frontend.Frontend
	}{{"jellyfin", Jellyfin{MachineID: "test"}}, {"emby", Emby{MachineID: "test"}}} {
		calls := 0
		sessions := frontendtest.Sessions{SessionsFunc: func(context.Context, frontend.SessionAccess) ([]frontend.Session, error) {
			return []frontend.Session{{ID: "session", Item: 5, Protocol: frontend.Protocol(tc.name), Device: frontend.Device{ID: "device"}}}, nil
		}, StartStreamFunc: func(context.Context, frontend.SessionAccess, string, frontend.StreamRequest) (string, error) {
			calls++
			return "/sessions/media/session/grant/file", nil
		}}
		inst, err := tc.front.Mount(context.Background(), frontend.Host{Identity: identity, Sessions: &detailPlannerStub{embeddedSessions: sessions}, Capabilities: frontendtest.Capabilities{}})
		if err != nil {
			t.Fatal(err)
		}
		for _, test := range []struct {
			session string
			status  int
		}{{"session", http.StatusTemporaryRedirect}, {"other", http.StatusNotFound}} {
			r := httptest.NewRequest("GET", "/Videos/"+ids.RatingKeyGUID(5)+"/stream?static=true&MediaSourceId="+handle+"&PlaySessionId="+test.session, nil)
			r.Header.Set("Authorization", `MediaBrowser Token="account-secret", DeviceId="device"`)
			w := httptest.NewRecorder()
			inst.Handler().ServeHTTP(w, r)
			if w.Code != test.status {
				t.Fatal(tc.name, test.session, w.Code, w.Body.String())
			}
		}
		if calls != 1 {
			t.Fatal(tc.name, calls)
		}
	}
}

func TestDirectFileAliasServesBytes(t *testing.T) {
	var path string
	inst, err := (Jellyfin{MachineID: "test"}).Mount(context.Background(), frontend.Host{
		Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
			return &frontend.Viewer{ID: 1}, nil
		}},
		Sessions: frontendtest.Sessions{
			SessionsFunc: func(context.Context, frontend.SessionAccess) ([]frontend.Session, error) {
				return []frontend.Session{{ID: "session", Item: 5, Protocol: "jellyfin", Device: frontend.Device{ID: "device"}, MediaPath: "/sessions/media/session/grant/file"}}, nil
			},
			StartStreamFunc: func(context.Context, frontend.SessionAccess, string, frontend.StreamRequest) (string, error) {
				t.Fatal("direct alias restarted the stream")
				return "", nil
			},
			ServeMediaFunc: func(w http.ResponseWriter, r *http.Request) {
				path = r.URL.Path
				if r.Header.Get("Range") != "bytes=0-3" {
					t.Fatalf("range %q", r.Header.Get("Range"))
				}
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write([]byte("abcd"))
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close(context.Background())
	r := httptest.NewRequest("GET", "/Videos/"+ids.RatingKeyGUID(5)+"/stream?static=true&PlaySessionId=session", nil)
	r.Header.Set("Authorization", `MediaBrowser Token="account-secret", DeviceId="device"`)
	r.Header.Set("Range", "bytes=0-3")
	w := httptest.NewRecorder()
	inst.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusPartialContent || w.Body.String() != "abcd" || path != "/sessions/media/session/grant/file" {
		t.Fatalf("status=%d body=%q path=%s", w.Code, w.Body.String(), path)
	}
}

type runningFileSessions struct {
	embeddedSessions
	ask func(id string, item frontend.RatingKey, version string) (string, bool)
}

func (s runningFileSessions) RunningFile(_ context.Context, _ frontend.SessionAccess, id string, item frontend.RatingKey, version string) (string, bool) {
	return s.ask(id, item, version)
}

// A piece of an original file that is on already goes to the address that serves
// it. Neither the title nor the list of plays is asked for again, so a database
// that doesn't answer keeps nobody waiting there.
func TestARunningFileAsksForNothingAgain(t *testing.T) {
	const (
		id      = "0f8fad5bd9cb469fa16570867728950e"
		dashed  = "0f8fad5b-d9cb-469f-a165-70867728950e"
		version = "82b0c3fc-7616-46da-8528-fc26ec5cb4ab"
	)
	item := ids.RatingKeyGUID(5)
	for _, tc := range []struct {
		name, query, session, version string
		front                         frontend.Frontend
	}{
		{"jellyfin", "static=true&playSessionId=" + dashed + "&mediaSourceId=" + item, id, "", Jellyfin{MachineID: "test"}},
		{"jellyfin version", "Static=true&PlaySessionId=" + id + "&MediaSourceId=" + version, id, version, Jellyfin{MachineID: "test"}},
		{"emby", "Static=true&PlaySessionId=" + id, id, "", Emby{MachineID: "test"}},
	} {
		served := ""
		sessions := runningFileSessions{embeddedSessions: frontendtest.Sessions{
			SessionsFunc: func(context.Context, frontend.SessionAccess) ([]frontend.Session, error) {
				t.Errorf("%s: asked for the list of plays", tc.name)
				return nil, context.DeadlineExceeded
			},
			ServeMediaFunc: func(w http.ResponseWriter, r *http.Request) {
				served = r.URL.Path
				w.WriteHeader(http.StatusPartialContent)
			},
		}, ask: func(id string, item frontend.RatingKey, version string) (string, bool) {
			if id != tc.session || item != 5 || version != tc.version {
				t.Errorf("%s: asked for play %q of %d in version %q", tc.name, id, item, version)
			}
			return "/sessions/media/" + id + "/grant/file", true
		}}
		inst, err := tc.front.Mount(context.Background(), frontend.Host{
			Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return &frontend.Viewer{ID: 1}, nil }},
			Sessions: sessions,
		})
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("GET", "/Videos/"+item+"/stream?"+tc.query, nil)
		r.Header.Set("Authorization", `MediaBrowser Token="account-secret", DeviceId="device"`)
		r.Header.Set("Range", "bytes=0-3")
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		if w.Code != http.StatusPartialContent || served != "/sessions/media/"+id+"/grant/file" {
			t.Errorf("%s: status %d from %q: %s", tc.name, w.Code, served, w.Body.String())
		}
		_ = inst.Close(context.Background())
	}
}

// An app that names another cut of the title with the same play never gets the one that
// is on: that request takes the whole way.
func TestAnotherCutIsNotServedFromTheRunningFile(t *testing.T) {
	const id, other = "0f8fad5bd9cb469fa16570867728950e", "82b0c3fc-7616-46da-8528-fc26ec5cb4ab"
	for _, front := range []frontend.Frontend{Jellyfin{MachineID: "test"}, Emby{MachineID: "test"}} {
		listed := false
		inst, err := front.Mount(context.Background(), frontend.Host{
			Identity:       frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return &frontend.Viewer{ID: 1}, nil }},
			Capabilities:   frontendtest.Capabilities{},
			VersionHandles: &testVersionHandles{item: 5, handle: other, denyMatch: true},
			Sessions: runningFileSessions{embeddedSessions: frontendtest.Sessions{
				SessionsFunc: func(context.Context, frontend.SessionAccess) ([]frontend.Session, error) {
					listed = true
					protocol := frontend.Protocol("jellyfin")
					if _, ok := front.(Emby); ok {
						protocol = "emby"
					}
					return []frontend.Session{{ID: id, Item: 5, Protocol: protocol, Device: frontend.Device{ID: "device"}, MediaPath: "/sessions/media/" + id + "/grant/file"}}, nil
				},
				ServeMediaFunc: func(http.ResponseWriter, *http.Request) { t.Error("the running cut was served for another one") },
			}, ask: func(string, frontend.RatingKey, string) (string, bool) {
				return "/sessions/media/" + id + "/grant/file", false
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("GET", "/Videos/"+ids.RatingKeyGUID(5)+"/stream?Static=true&PlaySessionId="+id+"&MediaSourceId="+other, nil)
		r.Header.Set("Authorization", `MediaBrowser Token="account-secret", DeviceId="device"`)
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		if w.Code != http.StatusNotFound || !listed {
			t.Errorf("status %d, ordinary session lookup: %t", w.Code, listed)
		}
		_ = inst.Close(context.Background())
	}
}
