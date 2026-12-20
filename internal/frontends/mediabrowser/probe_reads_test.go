package mediabrowser

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

// countingLazy counts the static reads that reach the lazy broker: each is
// a source preparation (for a catalogue title, a source search and a debrid
// lookup) unless the broker already holds the file.
type countingLazy struct {
	lazyStub
	reads []frontend.PlanRequest
}

func (s *countingLazy) ServeAuthenticated(w http.ResponseWriter, _ *http.Request, _ string, req frontend.PlanRequest) {
	s.reads = append(s.reads, req)
	w.WriteHeader(http.StatusPartialContent)
	_, _ = w.Write([]byte("abcdef"))
}

const infuseHeader = `MediaBrowser Client="Infuse-Direct", Device="Apple TV", DeviceId="infuse-device", Version="8.5.9", Token="account-secret"`

func mountProbeTest(t *testing.T, front frontend.Frontend) (frontend.Instance, *countingLazy) {
	t.Helper()
	viewer := &frontend.Viewer{ID: 1}
	lazy := &countingLazy{}
	inst, err := front.Mount(context.Background(), frontend.Host{
		Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }},
		Sessions: frontendtest.Sessions{PlanFunc: func(context.Context, frontend.PlanRequest) (frontend.PlayPlan, error) {
			return frontend.PlayPlan{Estimated: true, DirectPlay: true}, nil
		}},
		Capabilities: frontendtest.Capabilities{}, LazyStreams: lazy,
		SurfaceURL: func(context.Context, *http.Request) (string, error) { return "http://192.0.2.5:8096", nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	return inst, lazy
}

func staticRead(inst frontend.Instance, method string, key core.RatingKey, header, query string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "/Videos/"+ids.RatingKeyGUID(key)+"/stream?Static=true&MediaSourceId="+ids.RatingKeyGUID(key)+query, nil)
	if header != "" {
		r.Header.Set("Authorization", header)
	}
	r.Header.Set("Range", "bytes=0-")
	w := httptest.NewRecorder()
	inst.Handler().ServeHTTP(w, r)
	return w
}

// Infuse's search on 20 Dec 2026: for each result it opened the detail and
// read the file, with no PlaybackInfo, and every read prepared the title.
// Reading N titles nobody asked PlaybackInfo for now prepares none, and is
// answered as the preparation ended (404).
func TestProbeReadsOfUnpreparedTitlesPrepareNothing(t *testing.T) {
	for _, front := range []frontend.Frontend{Jellyfin{MachineID: "test"}, Emby{MachineID: "test"}} {
		inst, lazy := mountProbeTest(t, front)
		answered := 0
		inst.(*instance).playIntents.probe = func(playIntentKey) { answered++ }
		for n := int64(1); n <= 18; n++ {
			for _, method := range []string{"GET", "HEAD"} {
				key := core.MovieKey(555000 + n)
				if n%3 == 0 {
					key = core.EpisodeKey(1399, 1, int(n))
				}
				if w := staticRead(inst, method, key, infuseHeader, ""); w.Code != http.StatusNotFound {
					t.Fatalf("%T probe %s %d = %d %q", front, method, key, w.Code, w.Body.String())
				}
			}
		}
		if len(lazy.reads) != 0 || answered != 36 {
			t.Fatalf("%T: probes reached the lazy broker %d times, %d answered as probes", front, len(lazy.reads), answered)
		}
	}
}

// A play posts PlaybackInfo and then reads the file (Infuse ignores the
// PlaySessionId it was given): that read prepares the title, once, and the
// player's later range reads of it go on reaching the broker.
func TestStaticReadAfterPlaybackInfoStillPlays(t *testing.T) {
	inst, lazy := mountProbeTest(t, Jellyfin{MachineID: "test"})
	key := core.MovieKey(603)
	r := httptest.NewRequest("POST", "/Items/"+ids.RatingKeyGUID(key)+"/PlaybackInfo", strings.NewReader(`{"IsPlayback":false}`))
	r.Header.Set("Authorization", infuseHeader)
	w := httptest.NewRecorder()
	inst.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := staticRead(inst, "GET", key, infuseHeader, ""); w.Code != http.StatusPartialContent || len(lazy.reads) != 1 || lazy.reads[0].Item != key {
		t.Fatalf("play read = %d, broker reads %d", w.Code, len(lazy.reads))
	}
	if w := staticRead(inst, "GET", key, infuseHeader, ""); w.Code != http.StatusPartialContent || len(lazy.reads) != 2 {
		t.Fatalf("seek read = %d, broker reads %d", w.Code, len(lazy.reads))
	}
	// Another device's PlaybackInfo is not this device's play.
	other := strings.Replace(infuseHeader, `DeviceId="infuse-device"`, `DeviceId="other-device"`, 1)
	if w := staticRead(inst, "GET", key, other, ""); w.Code != http.StatusNotFound || len(lazy.reads) != 2 {
		t.Fatalf("other device read = %d, broker reads %d", w.Code, len(lazy.reads))
	}
}

// Reads the gate leaves alone: a URL token alone (a player handed the link,
// as Jellyfin for Android TV and external players read it), Infuse's
// download client, and local files, which no debrid service prepares.
func TestProbeGateKeepsOtherStaticReads(t *testing.T) {
	inst, lazy := mountProbeTest(t, Jellyfin{MachineID: "test"})
	if w := staticRead(inst, "GET", core.MovieKey(604), "", "&api_key=account-secret&DeviceId=player"); w.Code != http.StatusPartialContent || len(lazy.reads) != 1 {
		t.Fatalf("api_key read = %d %q, broker reads %d", w.Code, w.Body.String(), len(lazy.reads))
	}
	download := strings.Replace(infuseHeader, `Client="Infuse-Direct"`, `Client="Infuse-Download"`, 1)
	if w := staticRead(inst, "GET", core.MovieKey(605), download, ""); w.Code != http.StatusPartialContent || len(lazy.reads) != 2 {
		t.Fatalf("Infuse-Download read = %d, broker reads %d", w.Code, len(lazy.reads))
	}
	// The raw key the other static alias tests read is no catalogue title.
	if w := staticRead(inst, "GET", core.RatingKey(5), infuseHeader, ""); w.Code != http.StatusPartialContent || len(lazy.reads) != 3 {
		t.Fatalf("non-catalogue read = %d, broker reads %d", w.Code, len(lazy.reads))
	}
}

func TestPlayIntentsExpire(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	p := playIntents{now: func() time.Time { return now }, cap: 2}
	p.note(1, "device", core.MovieKey(1))
	if !p.recent(1, "device", core.MovieKey(1)) || p.recent(2, "device", core.MovieKey(1)) || p.recent(1, "other", core.MovieKey(1)) || p.recent(1, "device", core.MovieKey(2)) {
		t.Fatal("recent matched the wrong play")
	}
	now = now.Add(playIntentTTL)
	if p.recent(1, "device", core.MovieKey(1)) {
		t.Fatal("PlaybackInfo outlived playIntentTTL")
	}
	p.note(1, "device", core.MovieKey(2))
	p.note(1, "device", core.MovieKey(3))
	p.note(1, "device", core.MovieKey(4))
	if p.recent(1, "device", core.MovieKey(2)) || !p.recent(1, "device", core.MovieKey(4)) {
		t.Fatal("playIntents holds more than its cap")
	}
}
