package plex

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// Plex's HTML TV apps (Samsung, LG, VIDAA...) build their playback
// settings, MediaVersion included, from each Media's facts and streams.
// A version published without them is left out of MediaVersion, and Play
// then fails with "Unable to find setting item: MediaVersion" before any
// decision request. Those apps keep the estimate for a version that still
// needs a download; other Plex apps keep the factless shape from v0.3.35.
func TestTVAppsKeepFactsOnVersionsThatNeedDownload(t *testing.T) {
	for _, tc := range []struct {
		product, platform string
		wantFacts         bool
	}{
		{"Plex for Samsung", "Tizen", true},
		{"Plex for LG", "webOS", true},
		{"Plex for VIDAA", "VIDAA", true},
		{"Plex for Hisense", "", true},
		{"Plex for Smart TVs", "", true},
		{"Plex Web", "webOS", false},
		{"Plex for Android (TV)", "Android", false},
	} {
		t.Run(tc.product, func(t *testing.T) {
			f, _, resolver := configuredVariantFixture(t)
			plan := testVariantLists()[fightClub.Key][:2]
			plan[1].Availability = core.VersionFetch
			f.srv.setVariants(&configuredFakeVariants{fakeVariantResolver: resolver, plan: plan})
			path := "/library/metadata/" + fightClub.Key.String()
			media := configuredResponseMedia(t, f.get(t, path,
				"X-Plex-Product", tc.product, "X-Plex-Platform", tc.platform, "Accept", "application/json"), fightClub.Key)
			if len(media) != 2 || !media[0].Selected {
				t.Fatalf("want Auto selected plus one version: %+v", media)
			}
			fetch := media[1]
			video := false
			for _, s := range fetch.Part[0].Stream {
				video = video || int64(s.StreamType) == 1
			}
			if got := fetch.Height > 0 && video; got != tc.wantFacts {
				t.Fatalf("version needing a download: height=%d video stream=%t, want facts=%t", fetch.Height, video, tc.wantFacts)
			}
		})
	}
}

func TestTVAppsKeepColdVersionRowsAcrossDetailAndQueue(t *testing.T) {
	f, _, resolver := configuredVariantFixture(t)
	plan := testVariantLists()[fightClub.Key][:3]
	plan[0].Info = core.MediaInfo{Estimated: true}
	plan[1].Release = core.Release{ID: plan[1].ID}
	plan[1].Info = core.MediaInfo{Estimated: true}
	plan[2].Release = core.Release{ID: "local:version", Name: "My movie.mp4"}
	plan[2].Info = core.MediaInfo{Estimated: true, Container: "mp4"}
	plan[2].Availability = core.VersionInstant
	f.srv.setVariants(&configuredFakeVariants{fakeVariantResolver: resolver, plan: plan})

	path := "/library/metadata/" + fightClub.Key.String()
	var ids []int64
	for _, stage := range []struct{ method, path string }{
		{http.MethodGet, path},
		{http.MethodPost, "/playQueues?type=video&uri=" + url.QueryEscape(path)},
	} {
		req := httptest.NewRequest(stage.method, stage.path, nil)
		req.Header.Set("X-Plex-Token", ownerToken)
		req.Header.Set("X-Plex-Client-Identifier", "tv-version-facts")
		req.Header.Set("X-Plex-Product", "Plex for Samsung")
		req.Header.Set("Accept", "application/json")
		rec := httptest.NewRecorder()
		f.srv.ServeHTTP(rec, req)
		media := configuredResponseMedia(t, rec, fightClub.Key)
		if len(media) != 3 || !bool(media[0].Selected) || len(media[2].Part) != 1 || !strings.HasSuffix(media[2].Part[0].Key, ".mp4") {
			t.Fatalf("%s: expected the same three versions and Auto selected: %+v", stage.method, media)
		}
		for i, m := range media {
			if m.Height == 0 || len(m.Part) != 1 || len(m.Part[0].Stream) == 0 || m.Part[0].Stream[0].StreamType != 1 {
				t.Fatalf("%s: row %d missing video facts: %+v", stage.method, i, m)
			}
			if stage.method == http.MethodGet {
				ids = append(ids, int64(m.ID))
			} else if int64(m.ID) != ids[i] {
				t.Fatalf("queue changed version %d from %d to %d", i, ids[i], m.ID)
			}
		}
	}
}

// A viewer who can choose an exact release gets every listed release as a
// Media. HTML TV apps need file facts on those rows as well: a factless one
// stops Play after the queue, before any decision request. They get Auto's
// facts, so that their own choice between the rows stays on Auto.
func TestTVAppsKeepFactsOnListedReleaseChoices(t *testing.T) {
	const id = "listed-1080p"
	named := core.MediaInfo{Estimated: true, Container: "mkv", Streams: []core.StreamInfo{
		{Type: "video", Codec: "h264", Width: 1920, Height: 1080},
		{Type: "audio", Index: 1, Codec: "eac3", Channels: 6},
	}}
	for _, tc := range []struct {
		product, platform string
		info              core.MediaInfo
		wantFacts         bool
	}{
		{"Plex for Samsung", "Tizen", named, true},
		{"Plex for Samsung", "Tizen", core.MediaInfo{Estimated: true}, true},
		{"Plex for LG", "webOS", named, true},
		{"Plex for VIDAA", "VIDAA", named, true},
		{"Plex Web", "Chrome", named, false},
		{"Plex for Android (TV)", "Android", named, false},
		{"Plex for Apple TV", "tvOS", named, false},
	} {
		name := tc.product
		if len(tc.info.Streams) == 0 {
			name += " without parsed streams"
		}
		t.Run(name, func(t *testing.T) {
			f, _ := newVariantPlaybackFixture(t)
			f.srv.setVariants(testReleaseChoices{testEditions: testEditions{src: f.resolver}, choice: core.ReleaseVariant{
				ID: id, Label: "1080p WEB-DL", Info: tc.info, Availability: core.VersionCached,
				Release: core.Release{ID: id, Name: "Fight.Club.1999.1080p.WEB-DL", Size: 4 << 30,
					Info: core.ReleaseInfo{Height: 1080, Source: core.SourceWEBDL}},
			}})
			f.srv.setTestPolicy(testReleaseChoicePolicy{})
			path := "/library/metadata/" + fightClub.Key.String()
			for _, stage := range []struct{ method, path string }{
				{http.MethodGet, path},
				{http.MethodPost, "/playQueues?type=video&uri=" + url.QueryEscape(path)},
			} {
				req := httptest.NewRequest(stage.method, stage.path, nil)
				req.Header.Set("X-Plex-Token", ownerToken)
				req.Header.Set("X-Plex-Client-Identifier", "tv-release-choice-facts")
				req.Header.Set("X-Plex-Product", tc.product)
				req.Header.Set("X-Plex-Platform", tc.platform)
				req.Header.Set("Accept", "application/json")
				rec := httptest.NewRecorder()
				f.srv.ServeHTTP(rec, req)
				media := configuredResponseMedia(t, rec, fightClub.Key)
				if len(media) != 2 || !bool(media[0].Selected) || bool(media[1].Selected) || len(media[1].Part) != 1 {
					t.Fatalf("%s: want Auto selected plus one listed release: %+v", stage.method, media)
				}
				choice := media[1]
				video := false
				for _, s := range choice.Part[0].Stream {
					video = video || int64(s.StreamType) == 1
				}
				if got := choice.Height > 0 && video; got != tc.wantFacts {
					t.Errorf("%s: listed release: height=%d video stream=%t, want facts=%t", stage.method, choice.Height, video, tc.wantFacts)
				}
			}
		})
	}
}

// Plex's web players give the main Play action to a version they can play
// directly, before a better one they can't. That started a listed 1080p
// release on a Samsung TV where Auto was 4K. No fact of a listed release may
// differ from Auto's, whichever of the two is better. The title still says
// what the row is, and picking it plays that release.
func TestTVAppsOwnPlayStaysOnAuto(t *testing.T) {
	const id = "listed-release"
	media4K := core.MediaInfo{Container: "mkv", BitrateKbps: 60000, Size: 50 << 30, Duration: fightClub.Runtime, Streams: []core.StreamInfo{
		{Type: "video", Codec: "hevc", Profile: "Main 10", Width: 3840, Height: 2160, BitDepth: 10, BitrateKbps: 56000},
		{Type: "audio", Index: 1, Codec: "truehd", Channels: 8, Language: "en", BitrateKbps: 4000},
	}}
	media1080p := core.MediaInfo{Estimated: true, Container: "mp4", BitrateKbps: 8000, Streams: []core.StreamInfo{
		{Type: "video", Codec: "h264", Width: 1920, Height: 1080},
		{Type: "audio", Index: 1, Codec: "aac", Channels: 2, Language: "en"},
	}}
	release := func(name string, height int, size int64) core.Release {
		return core.Release{ID: id, Name: name, Size: size, Info: core.ReleaseInfo{Height: height, Source: core.SourceWEBDL}}
	}
	better := media4K
	better.Estimated = true
	lesser := media1080p
	lesser.Estimated = false
	for _, tc := range []struct {
		name         string
		auto, listed core.MediaInfo
		release      core.Release
		resolution   string
	}{
		{"listed 1080p, Auto 4K", media4K, media1080p, release("Fight.Club.1999.1080p.WEB-DL.H264", 1080, 4<<30), "1080p"},
		{"listed 4K, Auto 1080p", lesser, better, release("Fight.Club.1999.2160p.WEB-DL.HEVC", 2160, 50<<30), "2160p"},
		{"no rate known for Auto", core.MediaInfo{Estimated: true, Container: "mkv", Streams: media4K.Streams[:1]}, media1080p, release("Fight.Club.1999.1080p.WEB-DL.H264", 1080, 4<<30), "1080p"},
		{"listed release known by name only", media4K, core.MediaInfo{Estimated: true}, release("Fight.Club.1999.1080p.WEB-DL", 1080, 4<<30), "1080p"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, pb := newVariantPlaybackFixture(t)
			auto := core.ReleaseVariant{ID: "slot:auto", Label: "Auto", Auto: true, Info: tc.auto, Availability: core.VersionCached,
				Release: core.Release{ID: "auto-release", Name: "Fight.Club.1999.BluRay", Size: tc.auto.Size}}
			f.srv.setVariants(autoAndListed{testReleaseChoices{testEditions: testEditions{src: f.resolver}, choice: core.ReleaseVariant{
				ID: id, Label: "listed", Info: tc.listed, Availability: core.VersionCached, Release: tc.release,
			}}, auto})
			f.srv.setTestPolicy(testReleaseChoicePolicy{})
			path := "/library/metadata/" + fightClub.Key.String()
			request := func(method, path string) *httptest.ResponseRecorder {
				req := httptest.NewRequest(method, path, nil)
				req.Header.Set("X-Plex-Token", ownerToken)
				req.Header.Set("X-Plex-Client-Identifier", "tv-own-play")
				req.Header.Set("X-Plex-Product", "Plex for Samsung")
				req.Header.Set("X-Plex-Platform", "Tizen")
				req.Header.Set("Accept", "application/json")
				rec := httptest.NewRecorder()
				f.srv.ServeHTTP(rec, req)
				return rec
			}
			for _, stage := range []struct{ method, path string }{
				{http.MethodGet, path},
				{http.MethodPost, "/playQueues?type=video&uri=" + url.QueryEscape(path)},
			} {
				rec := request(stage.method, stage.path)
				rows := configuredResponseMedia(t, rec, fightClub.Key)
				if len(rows) != 2 || !bool(rows[0].Selected) || bool(rows[1].Selected) || len(rows[1].Part) != 1 {
					t.Fatalf("%s: want Auto selected plus one listed release: %+v", stage.method, rows)
				}
				facts, titles := playFacts(t, rec)
				if facts[0] != facts[1] {
					t.Errorf("%s: the app can tell the rows apart:\n Auto   %s\n listed %s", stage.method, facts[0], facts[1])
				}
				if rows[0].Height != tc.auto.Video().Height || rows[1].Part[0].ID == rows[0].Part[0].ID {
					t.Errorf("%s: Auto's height %d, part %d; listed part %d", stage.method, rows[0].Height, rows[0].Part[0].ID, rows[1].Part[0].ID)
				}
				if title := titles[1]; !strings.Contains(title, tc.resolution) {
					t.Errorf("%s: the listed release's title %q doesn't name its %s", stage.method, title, tc.resolution)
				}
			}
			rec := request(http.MethodGet, "/video/:/transcode/universal/decision?path="+url.QueryEscape(path)+
				"&mediaIndex=1&partIndex=0&protocol=dash&directPlay=1&directStream=1&hasMDE=1&session=tv-own-play")
			if rec.Code != http.StatusOK || len(pb.variantCalls) == 0 || !strings.Contains(fmt.Sprint(pb.variantCalls), id) {
				t.Errorf("picking the listed release: status %d, played %v", rec.Code, pb.variantCalls)
			}
		})
	}
}

// playFacts is every version of a response without what only names the row:
// IDs, paths, titles, the file size and which row is selected. The titles
// come separately.
func playFacts(t *testing.T, rec *httptest.ResponseRecorder) (facts, titles []string) {
	t.Helper()
	var root struct {
		MediaContainer struct {
			Metadata []struct {
				Media []map[string]any
			}
		}
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &root); err != nil || len(root.MediaContainer.Metadata) != 1 {
		t.Fatalf("response: %v: %s", err, rec.Body)
	}
	for _, media := range root.MediaContainer.Metadata[0].Media {
		titles = append(titles, fmt.Sprint(media["title"]))
		for _, name := range []string{"id", "title", "displayTitle", "selected"} {
			delete(media, name)
		}
		for _, part := range media["Part"].([]any) {
			part := part.(map[string]any)
			for _, name := range []string{"id", "key", "file", "size", "selected"} {
				delete(part, name)
			}
			for _, stream := range part["Stream"].([]any) {
				delete(stream.(map[string]any), "id")
				delete(stream.(map[string]any), "key")
			}
		}
		raw, err := json.Marshal(media)
		if err != nil {
			t.Fatal(err)
		}
		facts = append(facts, string(raw))
	}
	return facts, titles
}

type autoAndListed struct {
	testReleaseChoices
	auto core.ReleaseVariant
}

func (v autoAndListed) VersionSlots(context.Context, core.ResolveRequest, int, bool) ([]core.ReleaseVariant, error) {
	return []core.ReleaseVariant{v.auto}, nil
}
