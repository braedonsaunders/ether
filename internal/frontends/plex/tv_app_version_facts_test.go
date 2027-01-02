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
		open         string // an ordinary row that has no file yet
	}{
		{"listed 1080p, Auto 4K", media4K, media1080p, release("Fight.Club.1999.1080p.WEB-DL.H264", 1080, 4<<30), "1080p", ""},
		{"listed 4K, Auto 1080p", lesser, better, release("Fight.Club.1999.2160p.WEB-DL.HEVC", 2160, 50<<30), "2160p", ""},
		{"no rate known for Auto", core.MediaInfo{Estimated: true, Container: "mkv", Streams: media4K.Streams[:1]}, media1080p, release("Fight.Club.1999.1080p.WEB-DL.H264", 1080, 4<<30), "1080p", ""},
		{"an open 1080p row", media4K, core.MediaInfo{}, core.Release{Info: core.ReleaseInfo{Height: 1080}}, "1080p", core.VersionSelectorPrefix + "eyJrIjoicmVzb2x1dGlvbiIsImgiOjEwODB9"},
		{"an open second copy", media4K, core.MediaInfo{}, core.Release{}, "", core.VersionSelectorPrefix + "eyJrIjoiYWx0ZXJuYXRpdmUifQ"},
		{"listed release known by name only", media4K, core.MediaInfo{Estimated: true}, release("Fight.Club.1999.1080p.WEB-DL", 1080, 4<<30), "1080p", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, pb := newVariantPlaybackFixture(t)
			auto := core.ReleaseVariant{ID: "slot:auto", Label: "Auto", Auto: true, Info: tc.auto, Availability: core.VersionCached,
				Release: core.Release{ID: "auto-release", Name: "Fight.Club.1999.BluRay", Size: tc.auto.Size}}
			versions := autoAndListed{testReleaseChoices{testEditions: testEditions{src: f.resolver}, choice: core.ReleaseVariant{
				ID: id, Label: "listed", Info: tc.listed, Availability: core.VersionCached, Release: tc.release,
			}}, []core.ReleaseVariant{auto}}
			if tc.open != "" {
				versions.choice = core.ReleaseVariant{}
				row := core.ReleaseVariant{ID: tc.open, Release: tc.release, Info: core.MediaInfo{Estimated: true}}
				row.Release.ID = row.ID
				versions.rows = append(versions.rows, row)
			}
			f.srv.setVariants(versions)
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
			if tc.open != "" {
				return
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
			streams, _ := part["Stream"].([]any)
			for _, stream := range streams {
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
	rows []core.ReleaseVariant
}

func (v autoAndListed) VersionSlots(context.Context, core.ResolveRequest, int, bool) ([]core.ReleaseVariant, error) {
	return v.rows, nil
}

// The listed row shows Auto's tracks. A track chosen there means its language:
// the played file gives that language, or the ordinary choice when it has none,
// and never another language that happens to have the same number.
func TestTVAppsTrackChosenOnListedReleaseKeepsItsLanguage(t *testing.T) {
	const id = "listed-release"
	tracks := func(languages ...string) []core.StreamInfo {
		out := []core.StreamInfo{{Type: "video", Codec: "h264", Width: 1920, Height: 1080}}
		for _, kind := range []string{"audio", "subtitle"} {
			for _, language := range languages {
				st := core.StreamInfo{Type: kind, Index: len(out), Codec: "ac3", Channels: 6, Language: language}
				if kind == "subtitle" {
					st.Codec, st.Channels = "subrip", 0
				}
				out = append(out, st)
			}
		}
		return out
	}
	var ordinaryTracks map[int]string // what the case without a choice plays
	for _, tc := range []struct{ chosen, plays string }{{"", ""}, {"deu", "deu"}, {"fra", ""}, {"eng", "eng"}} {
		t.Run("chosen "+tc.chosen, func(t *testing.T) {
			f, pb := newVariantPlaybackFixture(t)
			auto := core.MediaInfo{Container: "mkv", BitrateKbps: 9000, Duration: fightClub.Runtime, Streams: tracks("en", "fr", "de")}
			pb.info = core.MediaInfo{Container: "mkv", BitrateKbps: 9000, Duration: fightClub.Runtime, Streams: tracks("de", "en")}
			f.srv.setVariants(autoAndListed{testReleaseChoices{testEditions: testEditions{src: f.resolver}, choice: core.ReleaseVariant{
				ID: id, Label: "listed", Availability: core.VersionCached, Release: core.Release{ID: id, Name: "Fight.Club.1999.1080p.WEB-DL", Size: 4 << 30},
			}}, []core.ReleaseVariant{{ID: "slot:auto", Label: "Auto", Auto: true, Info: auto, Availability: core.VersionCached,
				Release: core.Release{ID: "auto-release", Name: "Fight.Club.1999.1080p.BluRay"}}}})
			f.srv.setTestPolicy(testReleaseChoicePolicy{})
			type stream struct {
				ID         flexID   `json:"id"`
				StreamType int      `json:"streamType"`
				Language   string   `json:"languageCode"`
				Selected   flexBool `json:"selected"`
			}
			type wire struct {
				MediaContainer struct {
					Metadata []struct {
						Media []struct {
							Selected flexBool `json:"selected"`
							Part     []struct {
								ID     flexID   `json:"id"`
								Stream []stream `json:"Stream"`
							} `json:"Part"`
						} `json:"Media"`
					} `json:"Metadata"`
				} `json:"MediaContainer"`
			}
			request := func(method, path string) (out wire) {
				t.Helper()
				req := httptest.NewRequest(method, path, nil)
				for name, value := range map[string]string{"X-Plex-Token": ownerToken, "X-Plex-Client-Identifier": "tv-track",
					"X-Plex-Product": "Plex for Samsung", "X-Plex-Platform": "Tizen", "Accept": "application/json"} {
					req.Header.Set(name, value)
				}
				rec := httptest.NewRecorder()
				f.srv.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body)
				}
				if rec.Body.Len() > 0 {
					if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
						t.Fatal(err)
					}
				}
				return out
			}
			path := "/library/metadata/" + fightClub.Key.String()
			part := request(http.MethodGet, path).MediaContainer.Metadata[0].Media[1].Part[0]
			if tc.chosen != "" {
				ids := map[int]flexID{}
				for _, st := range part.Stream {
					if st.Language == tc.chosen {
						ids[st.StreamType] = st.ID
					}
				}
				request(http.MethodPut, fmt.Sprintf("/library/parts/%d?audioStreamID=%d&subtitleStreamID=%d", part.ID, ids[2], ids[3]))
			}
			played := map[int]string{}
			decided := request(http.MethodGet, "/video/:/transcode/universal/decision?path="+url.QueryEscape(path)+
				"&mediaIndex=1&partIndex=0&protocol=dash&directPlay=1&directStream=1&hasMDE=1&session=tv-track")
			for _, media := range decided.MediaContainer.Metadata[0].Media {
				if !media.Selected {
					continue
				}
				for _, st := range media.Part[0].Stream {
					if st.Selected {
						played[st.StreamType] += st.Language
					}
				}
			}
			t.Logf("chosen %q: plays sound %q, subtitles %q", tc.chosen, played[2], played[3])
			if len(pb.variantCalls) == 0 || !strings.Contains(pb.variantCalls[0], id) {
				t.Fatalf("played %v, want the listed release", pb.variantCalls)
			}
			want := tc.plays
			if want == "" {
				if tc.chosen != "" && (played[2] != ordinaryTracks[2] || played[3] != ordinaryTracks[3]) {
					t.Errorf("a language the file doesn't have: plays %v, the ordinary choice is %v", played, ordinaryTracks)
				}
				ordinaryTracks = played
				return
			}
			if played[2] != want || played[3] != want {
				t.Errorf("chosen %s: plays sound %q, subtitles %q", tc.chosen, played[2], played[3])
			}
		})
	}
}

// A Plex app takes a version by its file facts and sends it like a pick. So on
// every screen an app starts from, before anything plays, only Auto is
// described, for the episode pressed and for the ones the queue plays next.
// The TV apps built on the web player cannot take a row without facts: their
// rows carry Auto's.
func TestPlexAppIsGivenOnlyAutoToChoose(t *testing.T) {
	const onlyAuto, autoFacts, ownFacts = "only Auto described", "Auto's facts on every row", "own facts"
	episode := "/library/metadata/" + bbE1.Key.String()
	show := "/library/metadata/" + breakingBad.Key.String()
	for _, app := range []struct{ product, platform, want string }{
		{"Plex for Android (TV)", "Android", onlyAuto},
		{"Plex for Android (Mobile)", "Android", onlyAuto},
		{"Plex for iOS", "iOS", onlyAuto},
		{"Plex for Apple TV", "tvOS", onlyAuto},
		{"Plex for Roku", "Roku", onlyAuto},
		{"Plex for Windows", "Windows", onlyAuto},
		{"Plex HTPC", "Linux", onlyAuto},
		{"Plex Web", "Chrome", onlyAuto},
		{"Plex for a new device", "Other", onlyAuto},
		{"Plex for LG", "webOS", autoFacts},
		{"Plex for Samsung", "Tizen", autoFacts},
		{"Plezy", "Android", ownFacts},
	} {
		t.Run(app.product, func(t *testing.T) {
			f := newFixture()
			t.Cleanup(func() { f.srv.Close() })
			plan := append([]core.ReleaseVariant(nil), testVariantLists()[fightClub.Key][:2]...)
			plan[0].ID = core.KindAutoVersionID
			plan[1].Availability = core.VersionInstant
			f.srv.setVariants(&configuredFakeVariants{fakeVariantResolver: &fakeVariantResolver{}, plan: plan})
			for _, stage := range []struct {
				method, path string
				items        int
			}{
				{http.MethodGet, episode, 1},
				{http.MethodPost, "/playQueues?type=video&continuous=1&uri=" + url.QueryEscape(episode), 2},
				{http.MethodPost, "/playQueues?type=video&continuous=1&uri=" + url.QueryEscape(show), 2},
			} {
				req := httptest.NewRequest(stage.method, stage.path, nil)
				req.Header.Set("X-Plex-Token", ownerToken)
				req.Header.Set("X-Plex-Client-Identifier", "only-auto")
				req.Header.Set("X-Plex-Product", app.product)
				req.Header.Set("X-Plex-Platform", app.platform)
				req.Header.Set("Accept", "application/json")
				rec := httptest.NewRecorder()
				f.srv.ServeHTTP(rec, req)
				var body struct {
					MediaContainer struct {
						Metadata []struct {
							RatingKey string `json:"ratingKey"`
							Media     []struct {
								wireMedia
								VideoCodec string `json:"videoCodec"`
							}
						}
					}
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
					t.Fatalf("%s %s: %d %v", stage.method, stage.path, rec.Code, err)
				}
				if got := len(body.MediaContainer.Metadata); got != stage.items {
					t.Fatalf("%s %s: %d items, want %d", stage.method, stage.path, got, stage.items)
				}
				for _, item := range body.MediaContainer.Metadata {
					where := stage.method + " " + stage.path + " item " + item.RatingKey
					if len(item.Media) != 2 || item.Media[0].Height == 0 {
						t.Fatalf("%s: want Auto described plus one version: %+v", where, item.Media)
					}
					auto, other := item.Media[0], item.Media[1]
					described := other.Height > 0
					for _, p := range other.Part {
						for _, stream := range p.Stream {
							described = described || int64(stream.StreamType) == 1
						}
					}
					switch app.want {
					case onlyAuto:
						if described {
							t.Errorf("%s: the app can take the other row by itself: %+v", where, other)
						}
					case autoFacts:
						if other.Height != auto.Height || other.VideoCodec != auto.VideoCodec {
							t.Errorf("%s: the other row %dp %s beside Auto's %dp %s", where, other.Height, other.VideoCodec, auto.Height, auto.VideoCodec)
						}
					case ownFacts:
						if other.Height == auto.Height {
							t.Errorf("%s: a pick there needs the row's own facts: %+v", where, other)
						}
					}
				}
			}
		})
	}
}
