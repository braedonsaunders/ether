package plex

import (
	"encoding/xml"
	"net/http"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestPM4KLibrarySlash(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	rec := f.get(t, "/library/?X-Plex-Token="+ownerToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /library/ with token: got %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	var root struct{ XMLName xml.Name }
	if err := xml.Unmarshal(rec.Body.Bytes(), &root); err != nil || root.XMLName.Local != "MediaContainer" {
		t.Fatalf("expected Plex MediaContainer XML: %v, %s", err, rec.Body.String())
	}
}

func TestPM4KLibrarySlashCompatibility(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	for _, accept := range []string{"application/xml", "application/json"} {
		t.Run(accept, func(t *testing.T) {
			headers := map[string]string{"Accept": accept}
			canonical := f.request(t, http.MethodGet, "/library", headers)
			alias := f.request(t, http.MethodGet, "/library/", headers)
			if canonical.Code != http.StatusOK || alias.Code != canonical.Code || alias.Body.String() != canonical.Body.String() || alias.Header().Get("Content-Type") != canonical.Header().Get("Content-Type") {
				t.Fatalf("canonical: %d %s; alias: %d %s", canonical.Code, canonical.Body.String(), alias.Code, alias.Body.String())
			}
			head := f.request(t, http.MethodHead, "/library/", headers)
			if head.Code != http.StatusOK || head.Body.Len() != 0 || head.Header().Get("Content-Type") != canonical.Header().Get("Content-Type") {
				t.Fatalf("HEAD: %d body %q", head.Code, head.Body.String())
			}
		})
	}
	if rec := f.request(t, http.MethodGet, "/library/", map[string]string{"X-Plex-Token": ""}); rec.Code != http.StatusUnauthorized {
		t.Errorf("missing token: got %d, want 401", rec.Code)
	}
	if rec := f.get(t, "/library/not-a-real-endpoint"); rec.Code != http.StatusNotFound {
		t.Errorf("unknown endpoint: got %d, want 404", rec.Code)
	}
	f.srv.testAuth().users[friendToken] = core.User{ID: 2, Username: "friend", AllowedLibraries: []core.LibraryID{1}}
	if rec := f.get(t, "/library/", "X-Plex-Token", friendToken); rec.Code != http.StatusOK {
		t.Fatalf("friend library root: %d", rec.Code)
	}
	sections := f.get(t, "/library/sections", "X-Plex-Token", friendToken)
	if sections.Code != http.StatusOK || !strings.Contains(sections.Body.String(), `title="Movies"`) || strings.Contains(sections.Body.String(), `title="TV Shows"`) {
		t.Errorf("friend sections: %d %s", sections.Code, sections.Body.String())
	}
	if rec := f.get(t, "/library/sections/2/all", "X-Plex-Token", friendToken); rec.Code != http.StatusNotFound {
		t.Errorf("restricted section: got %d, want 404", rec.Code)
	}
}

func TestPM4KEstimatedMetadataKeepsAnonymousAudioStream(t *testing.T) {
	singleLang := issue624PlaceholderInfo()
	singleLang.Streams[1].Language = "ko"
	singleLang.Streams[1].Title = "Guessed Track"

	dualAudio := issue624PlaceholderInfo()
	dualAudio.Streams[1].Language = "ko"
	dualAudio.Streams[1].Title = "Guessed Track"
	dualAudio.Streams = append(dualAudio.Streams, core.StreamInfo{
		Index: 2, Type: "audio", Codec: "eac3", Language: "en", Channels: 6, ChannelLayout: "5.1(side)", SampleRate: 48000,
	})

	cases := []struct {
		name      string
		info      core.MediaInfo
		wantCodec string
	}{
		{"single-labelled", singleLang, "aac"},
		{"dual-audio", dualAudio, "eac3"},
	}

	paths := []string{
		"/library/metadata/" + fightClub.Key.String() + "?checkFiles=1&includeChapters=1",
		"/library/metadata/" + fightClub.Key.String() + "," + alien.Key.String() + "?checkFiles=1&includeChapters=1&includeMarkers=1",
	}

	for _, tc := range cases {
		for _, product := range []string{"PM4K", "Plex for Kodi", "Plex Web"} {
			for _, path := range paths {
				t.Run(tc.name+"/"+product+"/"+path, func(t *testing.T) {
					f := newFixture()
					defer f.srv.Close()
					f.playback.info = tc.info

					rec := f.get(t, path, "X-Plex-Product", product, "X-Plex-Language", "en")
					if rec.Code != http.StatusOK {
						t.Fatalf("GET %s (%s): %d %s", path, product, rec.Code, rec.Body.String())
					}
					body := rec.Body.String()
					tracks := audioTags(body)
					if product == "Plex Web" {
						if len(tracks) != 0 {
							t.Fatalf("Plex Web should omit guessed audio tracks, got %d: %s", len(tracks), body)
						}
						return
					}
					wantCount := 1
					if strings.Contains(path, ",") {
						wantCount = 2
					}
					if len(tracks) != wantCount {
						t.Fatalf("%s should keep one anonymous audio track per item (want %d, got %d): %s", product, wantCount, len(tracks), body)
					}
					for _, tag := range tracks {
						if streamAttr(tag, "selected") != "1" || streamAttr(tag, "default") != "1" || streamAttr(tag, "codec") != tc.wantCodec {
							t.Fatalf("unexpected anonymous audio stream: %s", tag)
						}
						if streamAttr(tag, "language") != "" || streamAttr(tag, "languageCode") != "" || streamAttr(tag, "languageTag") != "" || streamAttr(tag, "title") != "" {
							t.Fatalf("anonymous audio stream leaked guessed identity: %s", tag)
						}
						for _, leaked := range []string{"Korean", "English", "Guessed Track"} {
							if strings.Contains(streamAttr(tag, "displayTitle"), leaked) || strings.Contains(streamAttr(tag, "extendedDisplayTitle"), leaked) {
								t.Fatalf("anonymous audio display title leaked %q: %s", leaked, tag)
							}
						}
					}
				})
			}
		}
	}
}
