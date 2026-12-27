package plex

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/store"
)

// deadIndexer answers for some copies with an error, or not until the caller
// gives up.
type deadIndexer struct {
	*issue94Indexer
	dead  map[string]error
	hangs map[string]bool
}

var errCopyGone = errors.New("the indexer no longer has it")

func (i *deadIndexer) FetchNZB(ctx context.Context, r core.Release) ([]byte, error) {
	if i.hangs[r.ID] {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if err := i.dead[r.ID]; err != nil {
		return nil, err
	}
	return i.issue94Indexer.FetchNZB(ctx, r)
}

// listedCopies offers the single copies of a title beside its rows, as the
// server does.
type listedCopies struct {
	testEditions
	rs *resolver.Service
}

func (v listedCopies) ReleaseChoices(ctx context.Context, req core.ResolveRequest, live bool) ([]core.ReleaseVariant, error) {
	return v.rs.ReleaseChoices(ctx, req, live)
}

func (v listedCopies) CheckReleaseChoice(ctx context.Context, req core.ResolveRequest, release core.Release, actual core.MediaInfo) error {
	return v.rs.CheckReleaseChoice(ctx, req, release, actual)
}

func (v listedCopies) LookupReleaseChoice(_ context.Context, key core.RatingKey, id string) (core.Release, bool) {
	release, item, ok := v.rs.LookupReleaseMeta(id)
	return release, ok && item == key
}

// Somebody picks 1080p from the list and that copy is gone. Another copy of
// 1080p plays, else the next lower resolution, and Auto's 4K only as the last.
// Auto itself plays as ever.
func TestPlexPlaysThePickedResolutionFromAnotherCopy(t *testing.T) {
	wait := copyInsteadWait
	copyInsteadWait = 200 * time.Millisecond
	defer func() { copyInsteadWait = wait }()
	uhd := mobileSlotRelease("uhd", "Fjord.Harbor.1999.2160p.WEB-DL.H.265.DDP5.1-AAA", 20)
	gone := mobileSlotRelease("gone", "Fjord.Harbor.1999.1080p.BluRay.H.264.DDP5.1-BBB", 12)
	hd := mobileSlotRelease("hd", "Fjord.Harbor.1999.1080p.WEB-DL.H.264.DDP5.1-CCC", 6)
	sd := mobileSlotRelease("sd", "Fjord.Harbor.1999.720p.WEB-DL.H.264.DDP5.1-DDD", 3)
	hindi := mobileSlotRelease("hindi", "Fjord.Harbor.1999.HINDI.1080p.BluRay.H.264.DDP5.1-EEE", 11)
	hindi2 := mobileSlotRelease("hindi2", "Fjord.Harbor.1999.HINDI.1080p.WEB-DL.H.264.DDP5.1-FFF", 9)
	tamil := mobileSlotRelease("tamil", "Fjord.Harbor.1999.TAMIL.1080p.BluRay.H.264.DDP5.1-GGG", 10)
	multi := mobileSlotRelease("multi", "Fjord.Harbor.1999.MULTi.1080p.BluRay.H.264.DDP5.1-HHH", 11)
	multi2 := mobileSlotRelease("multi2", "Fjord.Harbor.1999.MULTi.1080p.BluRay.H.264.DDP5.1-III", 10)
	multiSD := mobileSlotRelease("multisd", "Fjord.Harbor.1999.MULTi.720p.BluRay.H.264.DDP5.1-JJJ", 5)
	untagged := mobileSlotRelease("untagged", "Fjord.Harbor.1999.1080p.WEB-DL.H.264.DDP5.1-KKK", 7)
	english := mobileSlotRelease("english", "Fjord.Harbor.1999.ENGLISH.1080p.WEB-DL.H.264.DDP5.1-LLL", 5)
	jpn := mobileSlotRelease("jpn", "Fjord.Harbor.1999.1080p.WEB-DL.H.264.DDP5.1-MMM", 6)
	jpnSD := mobileSlotRelease("jpnsd", "Fjord.Harbor.1999.720p.WEB-DL.H.264.DDP5.1-NNN", 3)
	audio := map[string][]string{"jpn": {"jpn"}, "jpnsd": {"jpn"}, "hindi": {"hin"}, "hindi2": {"hin"}, "tamil": {"tam"}, "multi": {"hin", "tam"},
		"multi2": {"tel", "kan"}, "multisd": {"hin", "tam"}, "untagged": {""}}
	for _, tc := range []struct {
		name, pick, plays string
		releases          []core.Release
		dead              map[string]error
		hangs             map[string]bool
		original          string // the language the film was made in
	}{
		{"another copy of 1080p", "gone", "hd", []core.Release{uhd, gone, hd, sd}, map[string]error{"gone": errCopyGone}, nil, ""},
		{"720p when no 1080p opens", "gone", "sd", []core.Release{uhd, gone, hd, sd}, map[string]error{"gone": errCopyGone, "hd": errCopyGone}, nil, ""},
		{"720p when there is no other 1080p", "gone", "sd", []core.Release{uhd, gone, sd}, map[string]error{"gone": errCopyGone}, nil, ""},
		{"Auto when nothing lower is there", "gone", "uhd", []core.Release{uhd, gone}, map[string]error{"gone": errCopyGone}, nil, ""},
		{"Auto when the others are refused", "gone", "uhd", []core.Release{uhd, gone, hd, sd}, map[string]error{"gone": errCopyGone, "hd": core.ErrDownloadLimit, "sd": core.ErrDownloadLimit}, nil, ""},
		{"Auto when the others hang", "gone", "uhd", []core.Release{uhd, gone, hd, sd}, map[string]error{"gone": errCopyGone}, map[string]bool{"hd": true, "sd": true}, ""},
		{"the picked copy when it opens", "gone", "gone", []core.Release{uhd, gone, hd, sd}, nil, nil, ""},
		{"Auto stays Auto", "", "uhd", []core.Release{uhd, gone, hd, sd}, map[string]error{"gone": errCopyGone}, nil, ""},
		{"another copy past dubs named as such", "gone", "hd", []core.Release{uhd, gone, hindi, tamil, hd, sd}, map[string]error{"gone": errCopyGone}, nil, ""},
		{"another copy past dubs only the file shows", "gone", "hd", []core.Release{uhd, gone, multi, multi2, hd, sd}, map[string]error{"gone": errCopyGone}, nil, ""},
		{"720p past a dub only the file shows", "gone", "sd", []core.Release{uhd, gone, multiSD, sd}, map[string]error{"gone": errCopyGone}, nil, ""},
		{"Auto when the others are dubs", "gone", "uhd", []core.Release{uhd, gone, hindi, multi, multiSD}, map[string]error{"gone": errCopyGone}, nil, ""},
		{"another dub for a dub", "hindi", "hindi2", []core.Release{hindi, hindi2}, map[string]error{"hindi": errCopyGone}, nil, ""},
		{"a copy whose audio has no language", "gone", "untagged", []core.Release{uhd, gone, untagged, sd}, map[string]error{"gone": errCopyGone}, nil, ""},
		{"another copy of a film in its own language", "gone", "jpn", []core.Release{uhd, gone, hindi, jpn, jpnSD}, map[string]error{"gone": errCopyGone}, nil, "ja"},
		{"720p of a film in its own language", "gone", "jpnsd", []core.Release{uhd, gone, hindi, jpnSD}, map[string]error{"gone": errCopyGone}, nil, "ja"},
		{"its own language when the pick named none", "multi", "jpn", []core.Release{uhd, multi, hindi, jpn, jpnSD}, map[string]error{"multi": errCopyGone}, nil, "ja"},
		{"720p in its own language when the pick named none", "multi", "jpnsd", []core.Release{uhd, multi, hindi, jpnSD}, map[string]error{"multi": errCopyGone}, nil, "ja"},
		{"its own language when the only copy in the viewer's is gone", "english", "jpn", []core.Release{uhd, english, hindi, jpn, jpnSD}, map[string]error{"english": errCopyGone}, nil, "ja"},
		{"the viewer's language before the film's own", "multi", "english", []core.Release{uhd, multi, jpn, english, jpnSD}, map[string]error{"multi": errCopyGone}, nil, "ja"},
	} {
		playPicked := func(t *testing.T, direct bool) {
			cfg := config.Defaults(t.TempDir())
			db, err := store.Open(t.Context(), t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			cfg.Cache.DisableSpeculation = true
			cfg.Cache.DetailWarmup = "off"
			rs := resolver.New(&deadIndexer{&issue94Indexer{tc.releases}, tc.dead, tc.hangs}, nil, nil, cfg, resolver.Options{})
			defer rs.Close()
			f := newFixture(func(d *testServerDeps) {
				setDepsConfig(d, func() config.Config { return cfg })
				d.DisableEnrichment = true
			})
			defer f.srv.Close()
			if tc.original != "" {
				film := f.catalog.titles[fightClub.Key]
				film.Language = tc.original
				f.catalog.titles[fightClub.Key] = film
			}
			tr := &issue94Transcoder{newFakeTranscoder(core.Decision{})}
			mgr, err := playback.New(playback.Deps{DB: db, State: f.state, Catalog: f.catalog, Resolver: rs, Engine: issue94Engine{}, Transcoder: tr,
				SelectProfile: func(c core.ClientCaps, u *core.User, _ string) core.QualityProfile { return rs.ProfileFor(c, u) },
				NativeProbe: func(_ context.Context, source core.MediaSource) (*core.MediaInfo, error) {
					info := mobileSlotProbe(source.ReleaseID())
					if langs, ok := audio[source.ReleaseID()]; ok {
						track := info.Streams[1]
						info.Streams = info.Streams[:1]
						for i, lang := range langs {
							track.Index, track.Language = i+1, lang
							info.Streams = append(info.Streams, track)
						}
					}
					return info, nil
				},
			}, cfg, playback.Options{DataDir: t.TempDir(), SessionSurface: func(string) string { return "" }})
			if err != nil {
				t.Fatal(err)
			}
			defer mgr.Close()
			f.srv.setPlayback(mgr)
			f.srv.setTranscoder(tr)
			f.srv.setVariants(listedCopies{testEditions{src: plezySlotVariants{rs, mgr}}, rs})
			f.srv.setTestPolicy(testReleaseChoicePolicy{})
			key := fightClub.Key
			path := "/library/metadata/" + key.String()
			headers := []string{"X-Plex-Product", "Plex Web", "X-Plex-Client-Identifier", "viewer-app", "X-Plex-Platform", "Chrome"}
			// A search has run, so the list holds the single copies.
			title, err := f.catalog.Get(t.Context(), key)
			if err != nil {
				t.Fatal(err)
			}
			if done := rs.RefillSearchCache(title); done != nil {
				<-done
			}
			rec := f.get(t, path+"?checkFiles=1&includeStreams=1", headers...)
			var body struct {
				Media []mobileSlotMedia `xml:"Video>Media"`
			}
			if err := xml.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK {
				t.Fatalf("detail HTTP %d: %v", rec.Code, err)
			}
			ik := playIdentityKey{userID: ownerUser.ID, clientID: "viewer-app", key: key}
			index := 0
			var listed []string
			for i, v := range f.srv.playIDs.pinned(ik, false, f.srv.now()).variants {
				listed = append(listed, v.ID)
				if tc.pick != "" && v.ID == releaseChoicePrefix+tc.pick {
					index = i
				}
			}
			if tc.pick != "" && index == 0 {
				t.Fatalf("the copy is not listed: %q in %+v", listed, body.Media)
			}
			if direct {
				// A player that opens the file asks for no decision first. The
				// title is partly watched: Auto then opens the copy that played
				// last, whatever its audio, so a refused one must not count.
				f.state.set(ownerUser.ID, core.WatchStatus{Key: key, ViewOffset: 73 * time.Minute, LastViewedAt: fixedNow})
				rec = f.get(t, body.Media[index].Part[0].Key, headers...)
				ps, ok := mgr.SessionFor(ownerUser.ID, "viewer-app", key)
				if !ok {
					t.Fatalf("nothing plays: HTTP %d %s", rec.Code, rec.Body.String())
				}
				if got := ps.Resolution.Release.ID; got != tc.plays {
					t.Errorf("plays %s, want %s", got, tc.plays)
				}
				rp, err := mgr.ResumePoint(t.Context(), ownerUser.ID, key)
				if err != nil || rp == nil {
					t.Fatalf("remembers nothing: %v", err)
				}
				if got := rp.Release.ID; got != tc.plays {
					t.Errorf("remembers %s, want %s", got, tc.plays)
				}
				return
			}
			q := url.Values{"path": {path}, "mediaIndex": {strconv.Itoa(index)}, "partIndex": {"0"}, "session": {"pick"},
				"protocol": {"hls"}, "directPlay": {"1"}, "directStream": {"1"}}
			rec = f.get(t, "/video/:/transcode/universal/decision?"+q.Encode(), headers...)
			ps, ok := mgr.SessionFor(ownerUser.ID, "viewer-app", key)
			if rec.Code != http.StatusOK || !ok || strings.Contains(rec.Body.String(), fmt.Sprintf(`generalDecisionCode="%d"`, codeGeneralError)) {
				t.Fatalf("nothing plays: HTTP %d %s", rec.Code, rec.Body.String())
			}
			if got := ps.Resolution.Release.ID; got != tc.plays {
				t.Errorf("plays %s, want %s", got, tc.plays)
			}
			if live := mgr.Sessions(); len(live) != 1 {
				t.Errorf("%d sessions are open", len(live))
			}
		}
		t.Run(tc.name, func(t *testing.T) { playPicked(t, false) })
		t.Run("file: "+tc.name, func(t *testing.T) { playPicked(t, true) })
	}
}

// storedShows serves its titles from the local mirror too.
type storedShows struct{ *fakeCatalog }

func (c storedShows) CachedGet(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	return c.Get(ctx, key)
}

// An episode is stored without a language: its show has it.
func TestOriginalLanguageOfAnEpisodeIsItsShows(t *testing.T) {
	f := newFixture(func(d *testServerDeps) { d.Catalog = storedShows{d.Catalog.(*fakeCatalog)} })
	show := f.catalog.titles[breakingBad.Key]
	show.Language = "ja"
	f.catalog.titles[breakingBad.Key] = show
	defer f.srv.Close()
	for _, tc := range []struct {
		title core.Title
		want  string
	}{
		{core.Title{Key: core.EpisodeKey(1396, 1, 1), Type: core.TypeEpisode, ShowKey: breakingBad.Key}, "ja"},
		{core.Title{Key: core.EpisodeKey(1396, 1, 1), Type: core.TypeEpisode, ShowKey: breakingBad.Key, Language: "ko"}, "ko"},
		{core.Title{Key: core.EpisodeKey(9, 1, 1), Type: core.TypeEpisode, ShowKey: core.ShowKey(9)}, ""},
		{core.Title{Key: fightClub.Key, Type: core.TypeMovie}, ""},
	} {
		if got := f.srv.originalLanguage(t.Context(), &tc.title); got != tc.want {
			t.Errorf("%s with %q: %q, want %q", tc.title.Key, tc.title.Language, got, tc.want)
		}
	}
}
