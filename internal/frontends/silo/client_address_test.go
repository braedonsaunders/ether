package silo

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/clientnet"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

// Behind two proxies in a row the headers name different machines. Sign-in and
// a title's versions both need the viewer's address.
func TestSignInAndVersionsBehindTwoProxies(t *testing.T) {
	viewer := &frontend.Viewer{ID: 7, Username: "alice"}
	needAddress := func(ctx context.Context) error {
		if ip, ok := frontend.ClientIP(ctx); !ok || ip.String() != "203.0.113.7" {
			return frontend.ErrUnauthorized
		}
		return nil
	}
	identity := testDeviceIdentity(frontendtest.Identity{
		SignInFunc: func(ctx context.Context, _, _ string, _ frontend.Device) (string, error) {
			return "access", needAddress(ctx)
		},
		ResolveFunc:      func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil },
		IssueRefreshFunc: func(context.Context, string, frontend.Device) (string, error) { return "refresh", nil },
	}, viewer)
	key := frontend.RatingKey(1000000000000001)
	media := frontend.MediaInfo{Container: "mp4", Duration: time.Minute, Streams: []frontend.StreamInfo{{Type: "video", Codec: "h264", Height: 1080}}}
	var logs bytes.Buffer
	inst, err := (Frontend{MachineID: "test"}).Mount(context.Background(), frontend.Host{
		Log: slog.New(slog.NewTextHandler(&logs, nil)), Identity: identity,
		Experience: frontendtest.Experience{ItemFunc: func(context.Context, frontend.ItemRequest) (frontend.ItemDetail, error) {
			return frontend.ItemDetail{Title: frontend.Title{Key: key, Type: "movie", Title: "Film", Released: time.Unix(10000, 0)}, Versions: []frontend.Version{{ID: "cut", Name: "cut", Media: media}}}, nil
		}},
		Sessions: frontendtest.Sessions{PlanFunc: func(context.Context, frontend.PlanRequest) (frontend.PlayPlan, error) {
			return frontend.PlayPlan{Estimated: true, Media: media}, nil
		}},
		SourceOffers: testSourceOffers{}, VersionHandles: testVersionHandles{}, IDs: ids.Codecs{Allocator: fileIDs{}},
		Capabilities: frontendtest.Capabilities{BuildFunc: func(ctx context.Context, _ frontend.CapabilityRequest) (frontend.CapabilityResult, error) {
			return frontend.CapabilityResult{}, needAddress(ctx)
		}},
		ClientIP: func(r *http.Request) (netip.Addr, bool) {
			ip, _ := clientnet.ClientNet(r, netip.MustParsePrefix("172.18.0.5/32"))
			return ip, ip.IsValid()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, path, body, client string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.RemoteAddr = "172.18.0.5:41000"
		r.Header.Set("X-Forwarded-For", client)
		r.Header.Set("X-Real-IP", "172.18.0.9")
		r.Header.Set("Authorization", "Bearer grant")
		r.Header.Set("X-Silo-Device-Id", "tv")
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		return w
	}
	if w := call("POST", "/api/v2/auth/login", `{"username":"alice","password":"pw"}`, "203.0.113.7"); w.Code != http.StatusOK {
		t.Fatalf("sign-in: %d %s", w.Code, w.Body)
	}
	page := "/api/v2/catalog/items/" + ids.RatingKeyGUID(key)
	if w := call("GET", page, "", "203.0.113.7"); w.Code != http.StatusOK || strings.Contains(w.Body.String(), `"versions":[]`) || logs.Len() != 0 {
		t.Fatalf("page: %d %s\n%s", w.Code, w.Body, logs.String())
	}
	for range 3 {
		if w := call("GET", page, "", "unknown"); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"versions":[]`) {
			t.Fatalf("page without an address: %d %s", w.Code, w.Body)
		}
	}
	if strings.Count(logs.String(), "silo title page sent without versions") != 1 {
		t.Fatalf("log of pages without versions: %s", logs.String())
	}
}
