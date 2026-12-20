package subtitles

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const odysseyRelease = "The.Odyssey.2026.IMAX.Multi.VF2.2160p.Bluray.RIP.Dv.Hdr10Plus.EAC3.5.1.x265-GiZ69"

// The Odyssey (2026) lists 2 h 52 min.
const odysseyRuntime = 172 * time.Minute

var (
	odysseyMachine = []any{
		map[string]any{"release_name": "The.Odyssey.2026.1080p.WEBRip.x264-AOC", "name": "SUBDL::the-odyssey-pl-1.zip", "url": "/subtitle/9000001-1.zip", "language": "PL", "ai_translated": true},
		map[string]any{"release_name": "The.Odyssey.2026.720p.WEB.h264-ETHEL", "name": "SUBDL::the-odyssey-pl-2.zip", "url": "/subtitle/9000001-2.zip", "language": "PL", "ai_translated": true},
	}
	odysseyHuman = map[string]any{"release_name": "The.Odyssey.2026.BDRip.x264-KNiVES", "name": "human.zip", "url": "/subtitle/9000001-4.zip", "language": "PL"}
)

// odysseyFake serves a SubDL search shaped like the one for The Odyssey
// (2026) on 20 Dec 2026: Polish files only for releases without the IMAX
// label, all flagged ai_translated. Tests add human files and move the clock.
type odysseyFake struct {
	t                   *testing.T
	svc                 *Service
	db                  *sql.DB
	mu                  sync.Mutex
	subs                []any
	searches, downloads int
	now                 time.Time
	// duration is the playing file's measured running time.
	duration   time.Duration
	translates bool
}

func newOdyssey(t *testing.T, subs ...any) *odysseyFake {
	t.Helper()
	f := &odysseyFake{t: t, db: store.OpenTest(t), subs: append(append([]any{}, odysseyMachine...), subs...), now: time.Unix(1_800_000_000, 0), duration: odysseyRuntime + 20*time.Second}
	mux := http.NewServeMux()
	mux.HandleFunc("/subtitles", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.searches++
		json.NewEncoder(w).Encode(map[string]any{"status": true, "subtitles": f.subs})
	})
	mux.HandleFunc("/subtitle/", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.downloads++
		f.mu.Unlock()
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		file, _ := zw.Create("pl.srt")
		file.Write([]byte("1\n00:00:01,000 --> 00:00:02,000\nCześć " + r.URL.Path + "\n\n"))
		zw.Close()
		w.Write(buf.Bytes())
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	f.svc = New(Options{SubDL: config.SubDL{Enabled: true, APIKey: "k"}, CacheDir: t.TempDir(), SubDLURL: srv.URL, SubDLDownloadURL: srv.URL})
	f.svc.now = func() time.Time { return f.now }
	return f
}

func (f *odysseyFake) add(sub any) {
	f.mu.Lock()
	f.subs = append(f.subs, sub)
	f.mu.Unlock()
}

// play runs one automatic lookup. Clearing the search negative cache stands
// for a later play; the budget database is kept, as it is across restarts.
func (f *odysseyFake) play() (track core.StreamInfo, attached bool, missed string) {
	f.t.Helper()
	f.svc.mu.Lock()
	f.svc.negative = map[string]time.Time{}
	f.svc.mu.Unlock()
	p := AutomaticPlayback{
		Title:  &core.Title{Key: core.MovieKey(1368337), Type: core.TypeMovie, IDs: core.IDs{TMDB: 1368337}, Runtime: odysseyRuntime},
		Viewer: 5, Playing: true, Languages: []string{"pl"}, SelectedAudio: "en",
		Preferences: Preferences{Mode: "always", Style: "normal"}, Release: odysseyRelease, Duration: f.duration,
	}
	target := AutomaticTarget{
		Current: func(context.Context) (AutomaticPlayback, error) { return p, nil },
		Attach: func(_ context.Context, _ AutomaticPlayback, st core.StreamInfo) error {
			track, attached = st, true
			return nil
		},
		NoMatch:    func(lang string) { missed = lang },
		Translates: f.translates,
	}
	if err := f.svc.RunAutomatic(context.Background(), NewAutomaticBudget(f.db), target); err != nil {
		f.t.Fatal(err)
	}
	return track, attached, missed
}

func (f *odysseyFake) counts() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.searches, f.downloads
}

// The IMAX release runs as long as the listed runtime, so a machine
// translation made for a release without the label is taken and labelled.
func TestAutomaticOdysseyFallsBackToLabelledMachineTranslation(t *testing.T) {
	f := newOdyssey(t)
	track, attached, missed := f.play()
	if _, downloads := f.counts(); !attached || missed != "" || downloads != 1 {
		t.Fatalf("attached=%v missed=%q downloads=%d", attached, missed, downloads)
	}
	if track.Language != "pl" || !track.MachineTranslated || !strings.HasSuffix(track.Title, "(machine translated)") || !strings.Contains(track.Title, "WEBRip.x264-AOC") {
		t.Fatalf("track: %+v", track)
	}
}

// An IMAX release that runs minutes longer than the listed runtime may be a
// different cut, so subtitles for releases without the label are refused, as
// they are when the file's running time was not measured.
func TestAutomaticIMAXWithAnotherRuntimeKeepsTheEdition(t *testing.T) {
	for name, duration := range map[string]time.Duration{"six minutes longer": odysseyRuntime + 6*time.Minute, "unmeasured": 0} {
		t.Run(name, func(t *testing.T) {
			f := newOdyssey(t, odysseyHuman)
			f.duration = duration
			_, attached, missed := f.play()
			if attached || missed != "pl" {
				t.Fatalf("attached=%v missed=%q", attached, missed)
			}
		})
	}
}

// A human translation of another release of the same cut beats every machine
// translation, including one for the exact release.
func TestAutomaticOdysseyPrefersHumanTranslation(t *testing.T) {
	f := newOdyssey(t,
		map[string]any{"release_name": odysseyRelease, "name": "exact-ai.zip", "url": "/subtitle/9000001-3.zip", "language": "PL", "ai_translated": true},
		odysseyHuman,
	)
	track, attached, _ := f.play()
	if !attached || track.MachineTranslated || strings.Contains(track.Title, "machine") || !strings.Contains(track.Title, "KNiVES") {
		t.Fatalf("attached=%v track=%+v", attached, track)
	}
}

// With Translate missing enabled, a provider's machine translation is not
// chosen: the miss is reported so the viewer's configured translation runs.
// A human subtitle still wins over both.
func TestAutomaticTranslateMissingBeatsProviderMachineTranslation(t *testing.T) {
	f := newOdyssey(t)
	f.translates = true
	_, attached, missed := f.play()
	if _, downloads := f.counts(); attached || missed != "pl" || downloads != 0 {
		t.Fatalf("first lookup: attached=%v missed=%q downloads=%d", attached, missed, downloads)
	}

	f = newOdyssey(t, odysseyHuman)
	f.translates = true
	track, attached, missed := f.play()
	if !attached || missed != "" || track.MachineTranslated || !strings.Contains(track.Title, "KNiVES") {
		t.Fatalf("human: attached=%v missed=%q track=%+v", attached, missed, track)
	}
}

// A saved machine-translated pick is replayed, then looked up again at most
// every three days. A human subtitle that appears later replaces it, which
// ends the checks.
func TestAutomaticReplayFindsALaterHumanSubtitle(t *testing.T) {
	f := newOdyssey(t)
	if track, attached, _ := f.play(); !attached || !track.MachineTranslated {
		t.Fatalf("first play: %v %+v", attached, track)
	}
	f.add(odysseyHuman)

	f.now = f.now.Add(24 * time.Hour)
	if track, attached, _ := f.play(); !attached || !track.MachineTranslated {
		t.Fatalf("next day: %v %+v", attached, track)
	}
	if searches, _ := f.counts(); searches != 1 {
		t.Fatalf("searched again before the recheck was due: %d", searches)
	}

	f.now = f.now.Add(2 * 24 * time.Hour)
	track, attached, _ := f.play()
	if searches, downloads := f.counts(); !attached || track.MachineTranslated || !strings.Contains(track.Title, "KNiVES") || searches != 2 || downloads != 2 {
		t.Fatalf("recheck: attached=%v searches=%d downloads=%d track=%+v", attached, searches, downloads, track)
	}

	f.now = f.now.Add(10 * 24 * time.Hour)
	track, attached, _ = f.play()
	if searches, _ := f.counts(); !attached || track.MachineTranslated || searches != 2 {
		t.Fatalf("after replacement: attached=%v searches=%d track=%+v", attached, searches, track)
	}
}

// Rechecks stop 30 days after the pick, so a title with no human subtitle
// is not searched on every play forever.
func TestAutomaticReplayRecheckIsBounded(t *testing.T) {
	f := newOdyssey(t)
	f.play()
	for day := 1; day <= 40; day++ {
		f.now = f.now.Add(24 * time.Hour)
		if track, attached, _ := f.play(); !attached || !track.MachineTranslated {
			t.Fatalf("day %d: %v %+v", day, attached, track)
		}
	}
	// The first search, then days 3, 6, ... 27 after the pick.
	if searches, downloads := f.counts(); searches != 10 || downloads != 1 {
		t.Fatalf("searches=%d downloads=%d", searches, downloads)
	}
}

// Once Translate missing is enabled, a machine pick saved earlier is not
// shown again: the configured translation runs, unless a recheck finds a
// human subtitle.
func TestAutomaticReplayWithTranslateMissing(t *testing.T) {
	f := newOdyssey(t)
	f.play()
	f.translates = true
	f.now = f.now.Add(24 * time.Hour)
	if _, attached, missed := f.play(); attached || missed != "pl" {
		t.Fatalf("saved machine pick: attached=%v missed=%q", attached, missed)
	}
	f.add(odysseyHuman)
	f.now = f.now.Add(3 * 24 * time.Hour)
	track, attached, missed := f.play()
	if !attached || missed != "" || track.MachineTranslated {
		t.Fatalf("recheck: attached=%v missed=%q track=%+v", attached, missed, track)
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
			{FileID: 2, Language: "en", MachineTranslated: true, Release: "Movie.2010.720p"},
		}, 2, true},
		{"wrong language is never a fallback", []Candidate{
			{FileID: 1, Language: "de", Release: release},
		}, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, machine := range []bool{true, false} {
				got, fallback := automaticCandidate(release, "en", Preferences{}, tc.candidates, automaticRules{machine: machine})
				var id int64
				if got != nil {
					id = got.FileID
				}
				// Without the machine tier, only a human choice remains.
				want, wantFallback := tc.want, tc.fallback
				if !machine && want != 0 && tc.candidates[want-1].Machine() {
					want, wantFallback = 0, false
				}
				if id != want || fallback != wantFallback {
					t.Fatalf("machine=%v: got %d fallback=%v, want %d fallback=%v", machine, id, fallback, want, wantFallback)
				}
			}
		})
	}
}

func TestIMAXRuntimeRule(t *testing.T) {
	title := &core.Title{Runtime: odysseyRuntime}
	for _, tc := range []struct {
		release  string
		duration time.Duration
		want     bool
	}{
		{odysseyRelease, odysseyRuntime + 59*time.Second, true},
		{odysseyRelease, odysseyRuntime - 45*time.Second, true},
		{odysseyRelease, odysseyRuntime + 61*time.Second, false},
		{odysseyRelease, odysseyRuntime + 8*time.Minute, false},
		{odysseyRelease, 0, false},
		{"The.Odyssey.2026.2160p.WEB", odysseyRuntime, false},
	} {
		if got := imaxFits(AutomaticPlayback{Title: title, Release: tc.release, Duration: tc.duration}); got != tc.want {
			t.Errorf("imaxFits(%s, %v) = %v", tc.release, tc.duration, got)
		}
	}
	if imaxFits(AutomaticPlayback{Title: &core.Title{}, Release: odysseyRelease, Duration: odysseyRuntime}) {
		t.Error("a title without a listed runtime must refuse")
	}
	// The label may be missing only on the subtitle side, and only the IMAX
	// label: an extended IMAX release still needs an extended subtitle.
	for _, tc := range []struct {
		release, candidate string
		imax, plain        bool
	}{
		{"Movie.2010.IMAX.2160p", "Movie.2010.1080p.WEB", true, false},
		{"Movie.2010.2160p", "Movie.2010.IMAX.1080p", false, false},
		{"Movie.2010.IMAX.Extended.2160p", "Movie.2010.1080p.WEB", false, false},
		{"Movie.2010.IMAX.Extended.2160p", "Movie.2010.Extended.1080p", true, false},
		{"Movie.2010.IMAX.2160p", "Movie.2010.IMAX.1080p", true, true},
	} {
		c := Candidate{Release: tc.candidate}
		if got := sameEdition(tc.release, c, true); got != tc.imax {
			t.Errorf("sameEdition(%q, %q, imax) = %v, want %v", tc.release, tc.candidate, got, tc.imax)
		}
		if got := sameEdition(tc.release, c, false); got != tc.plain {
			t.Errorf("sameEdition(%q, %q) = %v, want %v", tc.release, tc.candidate, got, tc.plain)
		}
	}
}

func TestMachineSelectionTitle(t *testing.T) {
	st := sidecarStream(0, "pl", selection{ProviderTitle: "SubDL", Release: "R", Machine: true})
	if st.Title != "PL (SubDL: R) (machine translated)" || !st.MachineTranslated {
		t.Fatalf("stream %q machine=%v", st.Title, st.MachineTranslated)
	}
	if st := sidecarStream(0, "pl", selection{ProviderTitle: "SubDL", Release: "R"}); strings.Contains(st.Title, "machine") || st.MachineTranslated {
		t.Fatalf("human title %q", st.Title)
	}
}
