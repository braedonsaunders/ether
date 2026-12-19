package plex

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestAndroidMobileMappedSlotFactsAndStoppedExactChoice(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	key := fightClub.Key
	auto := mkVariant("mobile-auto", "Auto", "", true, 1080, "hevc", "truehd", false, 27400)
	auto.Info.SyntheticBitrate = true
	auto.Info.Streams[1].Language, auto.Info.Streams[1].Channels = "en", 8
	alternative := mkVariant("mobile-bluray", "Same-quality version 1", "", false, 1080, "h264", "dts", false, 32300)
	alternative.ID = core.VersionSelectorPrefix + "eyJrIjoiYWx0ZXJuYXRpdmUifQ"
	alternative.Info.SyntheticBitrate = true
	alternative.Info.Streams[1].Language = "en"
	alternative.Availability = core.VersionFetch
	exact := alternative
	exact.ID, exact.Label = releaseChoicePrefix+exact.Release.ID, "Blu-ray"
	edition := mkVariant("mobile-extended", "Extended Cut", "Extended Cut", false, 1080, "hevc", "ac3", false, 21000)
	edition.ID = core.VersionSelectorPrefix + "eyJrIjoiZWRpdGlvbiJ9"
	edition.Info.Streams[1].Language = "en"
	plan := []core.ReleaseVariant{auto, alternative, exact, edition}
	f.srv.setVariants(&listSlotVariants{byKey: map[core.RatingKey][]core.ReleaseVariant{key: plan}})
	pb := &listProbePlayback{Playback: f.playback, resumed: map[core.RatingKey]listResumedEntry{}}
	f.srv.setPlayback(pb)
	const clientID = "mobile-slot-detail"
	headers := []string{"X-Plex-Product", "Plex for Android (Mobile)", "X-Plex-Platform", "Android", "X-Plex-Client-Identifier", clientID}
	path := "/library/metadata/" + key.String() + "?checkFiles=1"
	type part struct {
		Bitrate   int    `xml:"bitrate,attr"`
		Container string `xml:"container,attr"`
		Selected  int    `xml:"selected,attr"`
		Streams   []struct {
			Title    string `xml:"displayTitle,attr"`
			Language string `xml:"languageCode,attr"`
			Codec    string `xml:"codec,attr"`
			Channels int    `xml:"channels,attr"`
		} `xml:"Stream"`
	}
	type media struct {
		ID         int64  `xml:"id,attr"`
		Bitrate    int    `xml:"bitrate,attr"`
		Resolution string `xml:"videoResolution,attr"`
		VideoCodec string `xml:"videoCodec,attr"`
		AudioCodec string `xml:"audioCodec,attr"`
		Channels   int    `xml:"audioChannels,attr"`
		Selected   int    `xml:"selected,attr"`
		Part       part   `xml:"Part"`
	}
	read := func() []media {
		t.Helper()
		rec := f.get(t, path, headers...)
		var body struct {
			Media []media `xml:"Video>Media"`
		}
		if err := xml.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK || len(body.Media) != len(plan) {
			t.Fatalf("detail HTTP %d: %v %s", rec.Code, err, rec.Body.String())
		}
		return body.Media
	}
	before := read()
	for i, variant := range plan {
		row := before[i]
		want := variant.Info
		if row.Bitrate != want.BitrateKbps || row.Part.Bitrate != want.BitrateKbps ||
			row.Resolution != "1080" || row.VideoCodec != want.Video().Codec ||
			row.AudioCodec != plexCodec(want.Streams[1].Codec) || row.Channels != want.Streams[1].Channels ||
			row.Part.Container != "mkv" || len(row.Part.Streams) != 2 {
			t.Fatalf("Media[%d] lost release facts: %+v", i, row)
		}
		video, audio := row.Part.Streams[0], row.Part.Streams[1]
		if video.Codec != row.VideoCodec || strings.Contains(video.Title, "()") ||
			audio.Language != "eng" || audio.Channels != row.Channels || !strings.Contains(audio.Title, "English") {
			t.Fatalf("Media[%d] lost stream facts: %+v", i, row.Part.Streams)
		}
	}
	// Exact release admission saves the release and probe without a logical
	// slot selector. The same file is also listed as the same-quality slot.
	ik := playIdentityKey{userID: ownerUser.ID, clientID: clientID, key: key}
	f.srv.playIDs.admit(ik, before[2].ID, "mobile-play", exact.Release.ID, true, f.srv.now())
	f.srv.endVersionFlow(context.Background(), ik)
	probed := core.CloneMediaInfo(exact.Info)
	probed.Estimated, probed.SyntheticBitrate, probed.BitrateKbps = false, false, 32800
	pb.resumed[key] = listResumedEntry{info: probed, rel: exact.Release}
	after := read()
	if after[0].VideoCodec != "hevc" || after[0].Bitrate != 27400 ||
		after[0].Selected != 0 || after[1].Selected != 0 || after[3].Selected != 0 ||
		after[2].ID != before[2].ID || after[2].Selected != 1 || after[2].Part.Selected != 1 || after[2].Bitrate != 32800 {
		t.Fatalf("detail lost Auto facts or the exact choice after Stop: %+v", after)
	}
}

func TestCompactPlexPickerSourceFactsAndMobileManualOffers(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	auto := mkVariant("auto-source", "Auto", "", true, 1080, "h264", "ac3", false, 12000)
	auto.ID = core.KindAutoVersionID
	auto.Availability = core.VersionCached
	offer := mkVariant("manual-source", "Alternate", "", false, 1080, "hevc", "ac3", true, 8000)
	offer.Release.Name = "Fight Club 2160p DV WEB-DL.mkv"
	offer.Release.Size = 6_255_000_000 // 6000 kbps across the 139-minute runtime.
	offer.Availability = core.VersionFetch
	offer.Info.SyntheticBitrate = true
	unknown := offer
	unknown.ID, unknown.Release.ID = "unknown-source", "unknown-source"
	unknown.Release.Size = 0
	reportedRate := unknown
	reportedRate.ID, reportedRate.Release.ID = "reported-rate", "reported-rate"
	reportedRate.Release.Name = "Fight.Club.2160p.DV.WEB-DL.42.5Mbps.mkv"
	cold := unknown
	cold.ID = core.VersionSelectorPrefix + "eyJrIjoiYWx0ZXJuYXRpdmUifQ"
	cold.Release = core.Release{ID: cold.ID, Info: core.ReleaseInfo{Height: 1080}}
	cold.Label = "Same-quality version 1"
	f.srv.setVariants(&listSlotVariants{byKey: map[core.RatingKey][]core.ReleaseVariant{
		fightClub.Key: {auto, offer, unknown, reportedRate, cold},
	}})
	for _, client := range []struct {
		product, platform string
	}{
		{"Plex for Android (Mobile)", "Android"},
		{"Plex for Android (TV)", "Android"},
		{"Plex for Apple TV", "tvOS"},
		{"Plex Web", ""},
	} {
		t.Run(client.product, func(t *testing.T) {
			path := "/library/metadata/" + fightClub.Key.String()
			rec := f.get(t, path, "X-Plex-Product", client.product, "X-Plex-Platform", client.platform, "X-Plex-Client-Identifier", client.product)
			type row struct {
				ID         int64  `xml:"id,attr"`
				Title      string `xml:"title,attr"`
				Resolution string `xml:"videoResolution,attr"`
				Container  string `xml:"container,attr"`
				Bitrate    string `xml:"bitrate,attr"`
				Selected   int    `xml:"selected,attr"`
				Part       struct {
					Key       string     `xml:"key,attr"`
					Container string     `xml:"container,attr"`
					Bitrate   string     `xml:"bitrate,attr"`
					Streams   []struct{} `xml:"Stream"`
				} `xml:"Part"`
			}
			var body struct {
				Media []row `xml:"Video>Media"`
			}
			if err := xml.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK || len(body.Media) != 5 {
				t.Fatalf("picker: HTTP %d, %v, %s", rec.Code, err, rec.Body.String())
			}
			first, pick, noRate := body.Media[0], body.Media[1], body.Media[2]
			if first.Selected != 1 || !strings.Contains(first.Title, "Auto") || !strings.Contains(first.Title, "Ready") ||
				!strings.Contains(pick.Title, "Needs download") || pick.Bitrate != "6000" || pick.Part.Bitrate != "6000" ||
				noRate.Bitrate != "" || noRate.Part.Bitrate != "" {
				t.Fatalf("unexpected picker facts: %+v", body.Media)
			}
			rate, empty := body.Media[3], body.Media[4]
			if rate.Bitrate != "42500" || rate.Part.Bitrate != "42500" ||
				empty.Title != "Alt · Needs download" || empty.Resolution != "1080" || empty.Bitrate != "" || empty.Part.Bitrate != "" {
				t.Fatalf("unexpected reported-rate or cold-slot facts: %+v", body.Media)
			}
			if pick.Resolution != "4k" || !strings.Contains(pick.Title, "2160p") ||
				strings.Contains(pick.Title, "1080p") || strings.Contains(first.Title, "1080p") {
				t.Fatalf("picker should keep PMS resolution fields and show only 2160p in the title: %+v", body.Media)
			}
			if client.product == "Plex for Android (Mobile)" {
				if pick.ID == first.ID || pick.Part.Key == "" || pick.Container != "" || pick.Part.Container != "" || len(pick.Part.Streams) != 0 ||
					first.Container == "" || len(first.Part.Streams) != 2 {
					t.Fatalf("Mobile must keep the explicit Part and Auto's first-play facts: %+v", body.Media)
				}
			}
		})
	}
}

// This provider describes settings independently of its discovery cache.
// The Plex layer must project the supplied identities, not infer a count.
type configuredFakeVariants struct {
	*fakeVariantResolver
	plan []core.ReleaseVariant
}

func (v *configuredFakeVariants) VersionSlots(_ context.Context, req core.ResolveRequest, max int, labels bool) ([]core.ReleaseVariant, error) {
	out := append([]core.ReleaseVariant(nil), v.plan...)
	if labels {
		for i := range out {
			out[i].Label = fmt.Sprintf("Known release %d", i)
		}
	}
	return out, nil
}
func configuredVariantFixture(t *testing.T) (*variantFixture, *fakeVariantPlayback, *fakeVariantResolver) {
	f, p := newVariantPlaybackFixture(t)
	src := f.resolver
	plan := append([]core.ReleaseVariant(nil), testVariantLists()[fightClub.Key]...)
	f.srv.setVariants(&configuredFakeVariants{fakeVariantResolver: src, plan: plan})
	return f, p, src
}

type missingIssue1439Copy struct {
	*fakeVariantPlayback
	slot, missing, ready string
	attempts             []string
}

func (p *missingIssue1439Copy) PrepareExactVariant(ctx context.Context, u *core.User, k core.RatingKey, caps core.ClientCaps, release string) (*core.PlaySession, error) {
	p.attempts = append(p.attempts, release)
	if release == p.missing {
		return nil, core.ErrArticleMissing
	}
	offer := core.PlaybackVersionOfferDetails(ctx, release)
	if release != p.slot || !offer.SameTier || offer.Release.ID != p.missing {
		return nil, core.ErrVersionUnavailable
	}
	ps, err := p.fakeVariantPlayback.PrepareExactVariant(ctx, u, k, caps, p.ready)
	if err == nil {
		ps.Resolution.VersionSelector = p.slot
	}
	return ps, err
}

func TestPlexDecisionRetriesMissingCopyOnlyForQualitySlot(t *testing.T) {
	const slot = core.VersionSelectorPrefix + "eyJrIjoidGllciIsImgiOjEwODB9"
	const missing, ready = "missing-1080p", "ready-1080p"
	for _, tc := range []struct {
		name, selector string
		wantAttempts   []string
		wantCode       int
		wantRelease    string
	}{
		{"client picks quality slot", slot, []string{missing, slot}, codeDirectPlayOK, ready},
		{"pinned release", missing, []string{missing}, codeGeneralError, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pb := &missingIssue1439Copy{
				fakeVariantPlayback: &fakeVariantPlayback{fakePlayback: newFakePlayback(sampleInfo), variantProtocol: core.ProtocolHTTP},
				slot:                slot,
				missing:             missing,
				ready:               ready,
			}
			f := newVariantFixture(t, pb)
			auto := testVariantLists()[fightClub.Key][0]
			pick := mkVariant(missing, "1080p", "", false, 1080, "h264", "aac", false, 4000)
			pick.ID = tc.selector
			f.srv.setVariants(&configuredFakeVariants{fakeVariantResolver: f.resolver, plan: []core.ReleaseVariant{auto, pick}})

			path := "/library/metadata/" + fightClub.Key.String()
			headers := []string{"X-Plex-Product", "Plex Web", "Accept", "application/json"}
			media := configuredResponseMedia(t, f.get(t, path, headers...), fightClub.Key)
			if len(media) != 2 {
				t.Fatalf("expected Auto and the issued version, got %+v", media)
			}
			rec := f.get(t, "/video/:/transcode/universal/decision?path="+path+
				"&mediaIndex=1&mediaID="+fmt.Sprint(media[1].ID)+"&session=missing-article&directPlay=1&directStream=1&protocol=hls", headers...)
			if rec.Code != http.StatusOK || decodeJSON(t, rec)["generalDecisionCode"] != float64(tc.wantCode) {
				t.Fatalf("decision %d: %s", rec.Code, rec.Body.String())
			}
			if !slices.Equal(pb.attempts, tc.wantAttempts) {
				t.Fatalf("opens %v, want %v", pb.attempts, tc.wantAttempts)
			}
			ik := playIdentityKey{userID: ownerUser.ID, clientID: "client-1", key: fightClub.Key}
			got, ok := f.srv.playIDs.admittedPartRelease(ik, int64(media[1].ID))
			if got != tc.wantRelease || ok != (tc.wantRelease != "") {
				t.Fatalf("admitted release (%q, %t), want %q", got, ok, tc.wantRelease)
			}
		})
	}
}

type cachedAutoProbePlayback struct {
	*fakeVariantPlayback
	release string
	info    core.MediaInfo
}

func (p *cachedAutoProbePlayback) WithCachedVariantInfo(_ context.Context, _ *core.User, _ *core.Title, variants []core.ReleaseVariant) []core.ReleaseVariant {
	out := append([]core.ReleaseVariant(nil), variants...)
	for i := range out {
		if out[i].Release.ID == p.release {
			out[i].Info = p.info
		}
	}
	return out
}

func TestConfiguredAutoDetailUsesProbedReleaseWhilePickedSlotPlays(t *testing.T) {
	for _, source := range []string{"same playing release", "separately cached release"} {
		t.Run(source, func(t *testing.T) {
			pb := &fakeVariantPlayback{fakePlayback: newFakePlayback(sampleInfo)}
			pb.variantProtocol = core.ProtocolHTTP
			pb.info = issue624ProbedDualAudio("jpn")
			pb.info.Streams[1].Codec, pb.info.Streams[2].Codec = "flac", "flac"
			cached := &cachedAutoProbePlayback{fakeVariantPlayback: pb}
			f := newVariantFixture(t, cached)
			config := &configuredFakeVariants{fakeVariantResolver: f.resolver, plan: testVariantLists()[fightClub.Key]}
			f.srv.setVariants(config)
			config.plan[0].Info = issue624PlaceholderInfo()
			config.plan[0].Info.Streams[0].Width, config.plan[0].Info.Streams[0].Height = 3840, 2160
			if source == "same playing release" {
				config.plan[0].Release = config.plan[1].Release
			}
			headers := []string{"X-Plex-Product", "Plex Web"}
			path := "/library/metadata/" + fightClub.Key.String()
			before := mediaBlock(f.get(t, path, headers...).Body.String(), "Known release 0")
			if len(audioTags(before)) != 1 || !strings.Contains(before, `height="2160"`) {
				t.Fatalf("cold Auto should have the 4K placeholder: %s", before)
			}
			decision := f.get(t, "/video/:/transcode/universal/decision?path="+path+
				"&mediaIndex=1&session=picked&directPlay=1&directStream=1&protocol=hls", headers...)
			if decision.Code != 200 || !strings.Contains(decision.Body.String(), `decision="directplay"`) {
				t.Fatalf("picked version: %d %s", decision.Code, decision.Body.String())
			}
			if source == "separately cached release" {
				cached.release, cached.info = config.plan[0].Release.ID, pb.info
			}
			body := f.get(t, path, headers...).Body.String()
			_, auto, _ := strings.Cut(body, "<Media ")
			auto, _, _ = strings.Cut(auto, "</Media>")
			tracks := audioTags(auto)
			english := audioByLang(tracks, "eng")
			if !strings.Contains(auto, `height="1080"`) || len(tracks) != 2 ||
				streamAttr(english, "codec") != "flac" || streamAttr(english, "selected") != "1" {
				t.Fatalf("warm Auto should show 1080p and both real tracks with English selected: %s", auto)
			}
		})
	}

	t.Run("stable IDs beat stale positions with higher slots", func(t *testing.T) {
		f, pb, resolver := configuredVariantFixture(t)
		plan := testVariantLists()[fightClub.Key]
		plan[1].AboveProfileLimit = true
		plan[1].ID = core.VersionSelectorPrefix + "eyJrIjoidGllciIsImgiOjIxNjAsInMiOiJyZW11eCJ9"
		plan[2] = mkVariant("rel-1080-remux", "1080p Remux", "", false, 1080, "h264", "eac3", false, 9000)
		plan[2].ID = core.VersionSelectorPrefix + "eyJrIjoidGllciIsImgiOjEwODAsInMiOiJyZW11eCJ9"
		f.srv.setVariants(&configuredFakeVariants{fakeVariantResolver: resolver, plan: plan})
		path := "/library/metadata/" + fightClub.Key.String()
		headers := []string{"X-Plex-Product", "Plex for Apple TV", "Accept", "application/json"}
		media := configuredResponseMedia(t, f.get(t, path, headers...), fightClub.Key)
		if len(media) != 3 {
			t.Fatalf("expected Auto and two picks, got %+v", media)
		}
		if !media[0].Selected || media[1].Height != 0 || media[1].ID == media[0].ID || media[1].Part[0].Key == "" {
			t.Fatalf("expected Auto selected and the higher offer selectable without advertising its file facts: %+v", media)
		}
		base := "/video/:/transcode/universal/decision?path=" + path + "&mediaIndex=1"
		rec := f.get(t, base+"&session=auto&mediaID="+fmt.Sprint(media[0].ID), headers...)
		if rec.Code != http.StatusOK || pb.prepared != 1 || len(pb.variantCalls) != 0 {
			t.Fatalf("Auto opened a pick: HTTP %d, exact opens %v", rec.Code, pb.variantCalls)
		}
		rec = f.get(t, base+"&session=remux&key="+url.QueryEscape(media[2].Part[0].Key), headers...)
		if rec.Code != http.StatusOK || len(pb.variantCalls) != 1 || pb.variantCalls[0] != "rel-1080-remux" {
			t.Fatalf("1080p pick: HTTP %d, exact opens %v", rec.Code, pb.variantCalls)
		}
		start := httptest.NewRequest(http.MethodGet, strings.Replace(base, "/decision?", "/start.m3u8?", 1)+"&session=remux", nil)
		pr := &Request{User: &ownerUser, ClientID: "client-1"}
		play, err := f.srv.parsePlayRequest(start.WithContext(withRequest(start.Context(), pr)))
		if err != nil || play.partReleaseID != plan[2].ID {
			t.Fatalf("start with the same stale position: selector %q, error %v", play.partReleaseID, err)
		}
		rec = f.get(t, base+"&session=uhd&mediaID="+fmt.Sprint(media[1].ID), headers...)
		if rec.Code != http.StatusOK || len(pb.variantCalls) != 2 || pb.variantCalls[1] != plan[1].Release.ID {
			t.Fatalf("4K pick: HTTP %d, exact opens %v", rec.Code, pb.variantCalls)
		}
	})

}

func configuredResponseMedia(t *testing.T, r *httptest.ResponseRecorder, key core.RatingKey) []wireMedia {
	t.Helper()
	if r.Code != 200 {
		t.Fatalf("HTTP %d: %s", r.Code, r.Body.String())
	}
	var root any
	if e := json.Unmarshal(r.Body.Bytes(), &root); e != nil {
		t.Fatal(e)
	}
	var out []wireMedia
	var visit func(any)
	visit = func(x any) {
		switch v := x.(type) {
		case map[string]any:
			if v["ratingKey"] == key.String() {
				b, _ := json.Marshal(v["Media"])
				if e := json.Unmarshal(b, &out); e != nil {
					t.Fatal(e)
				}
				return
			}
			for _, child := range v {
				visit(child)
			}
		case []any:
			for _, child := range v {
				visit(child)
			}
		}
	}
	visit(root)
	if len(out) == 0 {
		t.Fatal("no playable Media")
	}
	return out
}
