package subtitles

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const odysseyRelease = "The.Odyssey.2026.IMAX.Multi.VF2.2160p.Bluray.RIP.Dv.Hdr10Plus.EAC3.5.1.x265-GiZ69"

// odysseySubDL serves a SubDL search shaped like the one for The Odyssey
// (2026): Polish files only for releases without the IMAX label, all flagged
// ai_translated, plus any extra human entries the test adds.
func odysseySubDL(t *testing.T, extra ...map[string]any) (*Service, *int) {
	t.Helper()
	subs := []any{
		map[string]any{"release_name": "The.Odyssey.2026.1080p.WEBRip.x264-AOC", "name": "SUBDL::the-odyssey-pl-1.zip", "url": "/subtitle/9000001-1.zip", "language": "PL", "ai_translated": true},
		map[string]any{"release_name": "The.Odyssey.2026.720p.WEB.h264-ETHEL", "name": "SUBDL::the-odyssey-pl-2.zip", "url": "/subtitle/9000001-2.zip", "language": "PL", "ai_translated": true},
	}
	for _, e := range extra {
		subs = append(subs, e)
	}
	downloads := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/subtitles", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"status": true, "subtitles": subs})
	})
	mux.HandleFunc("/subtitle/", func(w http.ResponseWriter, r *http.Request) {
		downloads++
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		f, _ := zw.Create("pl.srt")
		f.Write([]byte("1\n00:00:01,000 --> 00:00:02,000\nCześć " + r.URL.Path + "\n\n"))
		zw.Close()
		w.Write(buf.Bytes())
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	svc := New(Options{SubDL: config.SubDL{Enabled: true, APIKey: "k"}, CacheDir: t.TempDir(), SubDLURL: srv.URL, SubDLDownloadURL: srv.URL})
	svc.now = func() time.Time { return time.Unix(1_800_000_000, 0) }
	return svc, &downloads
}

func runOdyssey(t *testing.T, svc *Service) (core.StreamInfo, bool, string) {
	t.Helper()
	p := AutomaticPlayback{
		Title:  &core.Title{Key: core.MovieKey(1368337), Type: core.TypeMovie, IDs: core.IDs{TMDB: 1368337}},
		Viewer: 5, Playing: true, Languages: []string{"pl"}, SelectedAudio: "en",
		Preferences: Preferences{Mode: "always", Style: "normal"}, Release: odysseyRelease,
	}
	var track core.StreamInfo
	attached := false
	missed := ""
	target := AutomaticTarget{
		Current: func(context.Context) (AutomaticPlayback, error) { return p, nil },
		Attach: func(_ context.Context, _ AutomaticPlayback, st core.StreamInfo) error {
			track, attached = st, true
			return nil
		},
		NoMatch: func(lang string) { missed = lang },
	}
	if err := svc.RunAutomatic(context.Background(), NewAutomaticBudget(store.OpenTest(t)), target); err != nil {
		t.Fatal(err)
	}
	return track, attached, missed
}

// The Odyssey (2026), 20 Dec 2026: the IMAX release had only machine
// translated Polish files for other releases, and the viewer got nothing.
func TestAutomaticOdysseyFallsBackToLabelledMachineTranslation(t *testing.T) {
	svc, downloads := odysseySubDL(t)
	track, attached, missed := runOdyssey(t, svc)
	if !attached || missed != "" || *downloads != 1 {
		t.Fatalf("attached=%v missed=%q downloads=%d", attached, missed, *downloads)
	}
	if track.Language != "pl" || !strings.HasSuffix(track.Title, "(machine translated)") || !strings.Contains(track.Title, "WEBRip.x264-AOC") {
		t.Fatalf("track: %+v", track)
	}
}

// A human translation of another release of the same cut beats every machine
// translation, including one for the exact release.
func TestAutomaticOdysseyPrefersHumanTranslation(t *testing.T) {
	svc, _ := odysseySubDL(t,
		map[string]any{"release_name": odysseyRelease, "name": "exact-ai.zip", "url": "/subtitle/9000001-3.zip", "language": "PL", "ai_translated": true},
		map[string]any{"release_name": "The.Odyssey.2026.BDRip.x264-KNiVES", "name": "human.zip", "url": "/subtitle/9000001-4.zip", "language": "PL"},
	)
	track, attached, _ := runOdyssey(t, svc)
	if !attached || strings.Contains(track.Title, "machine") || !strings.Contains(track.Title, "KNiVES") {
		t.Fatalf("attached=%v track=%+v", attached, track)
	}
}

func TestAutomaticCandidateMachineTier(t *testing.T) {
	const release = "Movie.2010.1080p.WEB"
	for _, tc := range []struct {
		name       string
		candidates []Candidate
		want       int64 // 0: none
		fallback   bool
	}{
		{"human nearest beats machine exact", []Candidate{
			{FileID: 1, Language: "en", AITranslated: true, Release: release},
			{FileID: 2, Language: "en", Release: "Movie.2010.720p.BluRay"},
		}, 2, true},
		{"human exact beats machine hash", []Candidate{
			{FileID: 1, Language: "en", AITranslated: true, HashMatch: true},
			{FileID: 2, Language: "en", Release: release},
		}, 2, false},
		{"machine exact before machine nearest", []Candidate{
			{FileID: 1, Language: "en", AITranslated: true, Release: "Movie.2010.720p"},
			{FileID: 2, Language: "en", AITranslated: true, Release: release},
		}, 2, true},
		{"machine hash is still a fallback", []Candidate{
			{FileID: 1, Language: "en", AITranslated: true, HashMatch: true},
		}, 1, true},
		{"machine of another cut is refused", []Candidate{
			{FileID: 1, Language: "en", AITranslated: true, Release: "Movie.2010.Extended.1080p"},
		}, 0, false},
		{"human of another cut is refused, machine of the same cut taken", []Candidate{
			{FileID: 1, Language: "en", Release: "Movie.2010.Extended.1080p"},
			{FileID: 2, Language: "en", AITranslated: true, Release: "Movie.2010.720p"},
		}, 2, true},
		{"wrong language is never a fallback", []Candidate{
			{FileID: 1, Language: "de", Release: release},
		}, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, fallback := automaticCandidate(release, "en", Preferences{}, tc.candidates)
			var id int64
			if got != nil {
				id = got.FileID
			}
			if id != tc.want || fallback != tc.fallback {
				t.Fatalf("got %d fallback=%v, want %d fallback=%v", id, fallback, tc.want, tc.fallback)
			}
		})
	}
}

func TestMachineTranslationFlagsAreRead(t *testing.T) {
	os := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"data": []any{
			map[string]any{"attributes": map[string]any{"language": "pl", "release": "A", "machine_translated": true, "files": []any{map[string]any{"file_id": 1}}}},
			map[string]any{"attributes": map[string]any{"language": "pl", "release": "B", "files": []any{map[string]any{"file_id": 2}}}},
		}})
	}))
	defer os.Close()
	svc := New(Options{Config: config.OpenSubtitles{Enabled: true, APIKey: "k"}, CacheDir: t.TempDir(), BaseURL: os.URL})
	title := &core.Title{Key: core.MovieKey(1368337), Type: core.TypeMovie}
	cands, err := svc.SearchOnDemand(context.Background(), title, "pl", "A")
	if err != nil || len(cands) != 2 {
		t.Fatalf("%+v %v", cands, err)
	}
	for _, c := range cands {
		if c.AITranslated != (c.Release == "A") {
			t.Fatalf("OpenSubtitles machine_translated not read: %+v", c)
		}
	}

	sdl, _ := odysseySubDL(t)
	cands, err = sdl.SearchOnDemand(context.Background(), title, "pl", odysseyRelease)
	if err != nil || len(cands) != 2 || !cands[0].AITranslated || !cands[1].AITranslated {
		t.Fatalf("SubDL ai_translated not read: %+v %v", cands, err)
	}
}

func TestMachineSelectionTitle(t *testing.T) {
	st := sidecarStream(0, "pl", selection{ProviderTitle: "SubDL", Release: "R", Machine: true})
	if st.Title != "PL (SubDL: R) (machine translated)" {
		t.Fatalf("title %q", st.Title)
	}
	if st := sidecarStream(0, "pl", selection{ProviderTitle: "SubDL", Release: "R"}); strings.Contains(st.Title, "machine") {
		t.Fatalf("human title %q", st.Title)
	}
}
