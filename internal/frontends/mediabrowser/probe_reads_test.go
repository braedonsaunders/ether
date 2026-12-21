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

// probeTest mounts a frontend whose search answers with results.
type probeTest struct {
	inst    frontend.Instance
	lazy    *countingLazy
	results []core.RatingKey
}

func mountProbeTest(t *testing.T, front frontend.Frontend) *probeTest {
	t.Helper()
	viewer := &frontend.Viewer{ID: 1}
	p := &probeTest{lazy: &countingLazy{}}
	inst, err := front.Mount(context.Background(), frontend.Host{
		Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }},
		Sessions: frontendtest.Sessions{PlanFunc: func(context.Context, frontend.PlanRequest) (frontend.PlayPlan, error) {
			return frontend.PlayPlan{Estimated: true, DirectPlay: true}, nil
		}},
		Experience: frontendtest.Experience{SearchFunc: func(context.Context, *core.Viewer, core.Device, string, frontend.ItemQuery) (frontend.SearchPage, error) {
			var page core.Page
			for _, key := range p.results {
				typ := core.TypeMovie
				if key.Kind() == core.KindEpisode {
					typ = core.TypeEpisode
				}
				page.Items = append(page.Items, core.Title{Key: key, Type: typ, Title: "Result"})
			}
			page.Total = len(page.Items)
			return frontend.SearchPage{Page: page, TotalExact: true}, nil
		}},
		Capabilities: frontendtest.Capabilities{}, LazyStreams: p.lazy,
		SurfaceURL: func(context.Context, *http.Request) (string, error) { return "http://192.0.2.5:8096", nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	p.inst = inst
	return p
}

// search answers path (a search) to header's device with keys as results.
func (p *probeTest) search(t *testing.T, path, header string, keys ...core.RatingKey) {
	t.Helper()
	p.results = keys
	r := httptest.NewRequest("GET", path, nil)
	r.Header.Set("Authorization", header)
	w := httptest.NewRecorder()
	p.inst.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("search %s = %d %q", path, w.Code, w.Body.String())
	}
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

// infuseSearch is the search Infuse sends for viewer 1.
var infuseSearch = func() string {
	user, err := ids.GUID(ids.User, 1)
	if err != nil {
		panic(err)
	}
	return "/Users/" + user + "/Items?searchTerm=matrix&IncludeItemTypes=Movie,Series,Episode&Recursive=true&Limit=24"
}()

// Infuse's search on 20 Dec 2026: for each result it opened the detail and
// read the file, with no PlaybackInfo, and every read prepared the title.
// Reading the N titles a search just answered, before any PlaybackInfo for
// them, now prepares none, and is answered as the preparation ended (404).
func TestProbeReadsOfUnpreparedTitlesPrepareNothing(t *testing.T) {
	for _, front := range []frontend.Frontend{Jellyfin{MachineID: "test"}, Emby{MachineID: "test"}} {
		p := mountProbeTest(t, front)
		answered := 0
		p.inst.(*instance).listings.probe = func(listingKey) { answered++ }
		var keys []core.RatingKey
		for n := int64(1); n <= 18; n++ {
			key := core.MovieKey(555000 + n)
			if n%3 == 0 {
				key = core.EpisodeKey(1399, 1, int(n))
			}
			keys = append(keys, key)
		}
		p.search(t, infuseSearch, infuseHeader, keys[:9]...)
		p.search(t, "/Search/Hints?searchTerm=matrix", infuseHeader, keys[9:]...)
		for _, key := range keys {
			for _, method := range []string{"GET", "HEAD"} {
				if w := staticRead(p.inst, method, key, infuseHeader, ""); w.Code != http.StatusNotFound {
					t.Fatalf("%T probe %s %d = %d %q", front, method, key, w.Code, w.Body.String())
				}
			}
		}
		if len(p.lazy.reads) != 0 || answered != 36 {
			t.Fatalf("%T: probes reached the lazy broker %d times, %d answered as probes", front, len(p.lazy.reads), answered)
		}
	}
}

// Infuse also opens a file with no PlaybackInfo (upstream's
// TestInfuseStaticStreamOpensWithoutPlaybackInfo), for example on resume
// after Ether restarted. A read of an item no search just answered to the
// device prepares it, as before, and so does a play after the probe: a
// listing answers one read per method, and PlaybackInfo ends it.
func TestStaticReadsOutsideAProbeStillPlay(t *testing.T) {
	p := mountProbeTest(t, Jellyfin{MachineID: "test"})
	reads := func(want int) {
		t.Helper()
		if len(p.lazy.reads) != want {
			t.Fatalf("broker reads %d, want %d", len(p.lazy.reads), want)
		}
	}
	// No search: the bare HEAD and GET prepare.
	for _, method := range []string{"HEAD", "GET"} {
		if w := staticRead(p.inst, method, core.MovieKey(601), infuseHeader, ""); w.Code != http.StatusPartialContent {
			t.Fatalf("unlisted %s = %d %q", method, w.Code, w.Body.String())
		}
	}
	reads(2)
	// Listed, probed once per method, then played without PlaybackInfo.
	p.search(t, infuseSearch, infuseHeader, core.MovieKey(602), core.MovieKey(603))
	for _, method := range []string{"HEAD", "GET"} {
		if w := staticRead(p.inst, method, core.MovieKey(602), infuseHeader, ""); w.Code != http.StatusNotFound {
			t.Fatalf("probe %s = %d", method, w.Code)
		}
	}
	reads(2)
	for _, method := range []string{"HEAD", "GET", "GET"} {
		if w := staticRead(p.inst, method, core.MovieKey(602), infuseHeader, ""); w.Code != http.StatusPartialContent {
			t.Fatalf("play %s after probe = %d", method, w.Code)
		}
	}
	reads(5)
	// Listed, then PlaybackInfo: the read that follows is the play.
	r := httptest.NewRequest("POST", "/Items/"+ids.RatingKeyGUID(core.MovieKey(603))+"/PlaybackInfo", strings.NewReader(`{"IsPlayback":false}`))
	r.Header.Set("Authorization", infuseHeader)
	w := httptest.NewRecorder()
	p.inst.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := staticRead(p.inst, "GET", core.MovieKey(603), infuseHeader, ""); w.Code != http.StatusPartialContent {
		t.Fatalf("play after PlaybackInfo = %d", w.Code)
	}
	reads(6)
	// Another device's search is not this device's probe.
	p.search(t, infuseSearch, strings.Replace(infuseHeader, `DeviceId="infuse-device"`, `DeviceId="other-device"`, 1), core.MovieKey(604))
	if w := staticRead(p.inst, "GET", core.MovieKey(604), infuseHeader, ""); w.Code != http.StatusPartialContent {
		t.Fatalf("read listed to another device = %d", w.Code)
	}
	reads(7)
}

// Reads the gate leaves alone even right after a search listed the item: a
// URL token alone (a player handed the link, as Jellyfin for Android TV and
// external players read it), Infuse's download client, and local files,
// which no debrid service prepares.
func TestProbeGateKeepsOtherStaticReads(t *testing.T) {
	p := mountProbeTest(t, Jellyfin{MachineID: "test"})
	download := strings.Replace(infuseHeader, `Client="Infuse-Direct"`, `Client="Infuse-Download"`, 1)
	p.search(t, infuseSearch, infuseHeader, core.MovieKey(604), core.RatingKey(5))
	p.search(t, infuseSearch, download, core.MovieKey(605))
	if w := staticRead(p.inst, "GET", core.MovieKey(604), "", "&api_key=account-secret&DeviceId=infuse-device"); w.Code != http.StatusPartialContent || len(p.lazy.reads) != 1 {
		t.Fatalf("api_key read = %d %q, broker reads %d", w.Code, w.Body.String(), len(p.lazy.reads))
	}
	if w := staticRead(p.inst, "GET", core.MovieKey(605), download, ""); w.Code != http.StatusPartialContent || len(p.lazy.reads) != 2 {
		t.Fatalf("Infuse-Download read = %d, broker reads %d", w.Code, len(p.lazy.reads))
	}
	// The raw key the other static alias tests read is no catalogue title.
	if w := staticRead(p.inst, "GET", core.RatingKey(5), infuseHeader, ""); w.Code != http.StatusPartialContent || len(p.lazy.reads) != 3 {
		t.Fatalf("non-catalogue read = %d, broker reads %d", w.Code, len(p.lazy.reads))
	}
}

func TestSearchListingsExpire(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	s := searchListings{now: func() time.Time { return now }, cap: 2}
	s.list(1, "device", []core.RatingKey{core.MovieKey(1)})
	if s.take(2, "device", core.MovieKey(1), "GET") || s.take(1, "other", core.MovieKey(1), "GET") || s.take(1, "device", core.MovieKey(2), "GET") {
		t.Fatal("take matched the wrong listing")
	}
	if !s.take(1, "device", core.MovieKey(1), "GET") || s.take(1, "device", core.MovieKey(1), "GET") || !s.take(1, "device", core.MovieKey(1), "HEAD") {
		t.Fatal("a listing answers one read per method")
	}
	s.list(1, "device", []core.RatingKey{core.MovieKey(1)})
	s.forget(1, "device", core.MovieKey(1))
	if s.take(1, "device", core.MovieKey(1), "GET") {
		t.Fatal("PlaybackInfo did not end the listing")
	}
	s.list(1, "device", []core.RatingKey{core.MovieKey(1)})
	now = now.Add(probeWindow)
	if s.take(1, "device", core.MovieKey(1), "GET") {
		t.Fatal("listing outlived probeWindow")
	}
	s.list(1, "device", []core.RatingKey{core.MovieKey(2), core.MovieKey(3), core.MovieKey(4)})
	if s.take(1, "device", core.MovieKey(2), "GET") || !s.take(1, "device", core.MovieKey(4), "GET") {
		t.Fatal("searchListings holds more than its cap")
	}
}
