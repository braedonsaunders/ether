package subtitles

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lifecycle"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	projectorRelease = "Movie.2010.2160p.BluRay.x265-A"
	phoneRelease     = "Movie.2010.1080p.WEB.x264-B"
)

var film = &core.Title{Key: core.MovieKey(27205), Type: core.TypeMovie, Title: "Movie", Year: 2010}

// releaseFiles is a plugin with one file for each release named, numbered from 41. While
// broken is set a download brings nothing.
type releaseFiles struct {
	releases  []string
	broken    bool
	searches  int
	downloads []int64
}

func (*releaseFiles) ID() string { return "releases" }

func (p *releaseFiles) Search(_ context.Context, _ *core.Title, lang, _ string, _ int64) ([]Candidate, error) {
	p.searches++
	var out []Candidate
	for i, release := range p.releases {
		out = append(out, Candidate{FileID: int64(41 + i), Language: lang, Release: release, Provider: "Releases", ProviderID: "releases", PluginID: "releases"})
	}
	return out, nil
}

func (*releaseFiles) Pick(ctx context.Context, _ *core.Title, _ Candidate) (context.Context, error) {
	return ctx, nil
}

func (p *releaseFiles) Download(_ context.Context, c Candidate) ([]byte, error) {
	p.downloads = append(p.downloads, c.FileID)
	if p.broken {
		return nil, errors.New("broken file")
	}
	return fmt.Appendf(nil, "1\n00:00:01,000 --> 00:00:02,000\nFile %d\n", c.FileID), nil
}

// releasePlays is a server whose viewers play one film as several releases.
type releasePlays struct {
	t        *testing.T
	svc      *Service
	provider *releaseFiles
	budget   *AutomaticBudget
	now      time.Time
}

func newReleasePlays(t *testing.T, releases ...string) *releasePlays {
	f := &releasePlays{t: t, provider: &releaseFiles{releases: releases}, budget: NewAutomaticBudget(store.OpenTest(t)), now: time.Date(2026, 12, 24, 18, 0, 0, 0, time.UTC)}
	f.restart()
	return f
}

// restart is a server that has none of the stored files.
func (f *releasePlays) restart() {
	f.svc = New(Options{CacheDir: f.t.TempDir(), Now: func() time.Time { return f.now }})
	f.svc.RegisterPluginProvider(f.provider)
}

func (f *releasePlays) playback(viewer int64, release string) AutomaticPlayback {
	p := automaticFixture()
	p.Title, p.Viewer, p.Release = film, viewer, release
	return p
}

// play returns the text of the subtitle that a running play of the release gets, if any.
func (f *releasePlays) play(viewer int64, release string) string {
	f.t.Helper()
	var text string
	p := f.playback(viewer, release)
	if err := f.svc.RunAutomatic(f.t.Context(), f.budget, AutomaticTarget{
		Current: func(context.Context) (AutomaticPlayback, error) { return p, nil },
		Attach: func(_ context.Context, _ AutomaticPlayback, st core.StreamInfo) error {
			r, _, err := f.svc.OpenFormat(st.ExternalURL, "srt")
			if err != nil {
				return err
			}
			defer r.Close()
			raw, err := io.ReadAll(r)
			text = string(raw)
			return err
		},
	}); err != nil && !f.provider.broken {
		f.t.Fatal(err)
	}
	return text
}

// playOffer is play for an app that is offered the track with the title and reads it from
// its address. A track that may not be selected is not offered.
func (f *releasePlays) playOffer(viewer int64, release string) string {
	f.t.Helper()
	ctx, p, src := f.t.Context(), f.playback(viewer, release), PreparedTrackSource{ReleaseID: release}
	var work lifecycle.Group
	defer work.Close()
	tracks := f.svc.PrepareTracks(ctx, work.Start, f.budget, p, src, time.Now().Add(10*time.Second))
	if len(tracks) != 1 {
		f.t.Fatalf("tracks %+v", tracks)
	}
	playID := fmt.Sprint(viewer, release, f.now)
	offered := f.svc.CanSelectPreparedTrack(ctx, f.budget, viewer, film.Key, playID, src, tracks[0].ExternalURL)
	r, _, err := f.svc.OpenPreparedTrack(ctx, work.Start, f.budget, viewer, film.Key, playID, src, tracks[0].ExternalURL, "srt")
	if err != nil {
		f.t.Fatal(err)
	}
	defer r.Close()
	raw, err := io.ReadAll(r)
	if err != nil || offered != (len(raw) != 0) && !f.provider.broken {
		f.t.Fatalf("offered %v, read %q, %v", offered, raw, err)
	}
	return string(raw)
}

func (f *releasePlays) ways() map[string]func(int64, string) string {
	return map[string]func(int64, string) string{"while playing": f.play, "offered track": f.playOffer}
}

func (f *releasePlays) downloaded(want ...int64) {
	f.t.Helper()
	if fmt.Sprint(f.provider.downloads) != fmt.Sprint(want) {
		f.t.Fatalf("downloaded %v, want %v", f.provider.downloads, want)
	}
}

// Each release that a viewer plays may bring one file, and only when it is played.
func TestAutomaticFileForEachReleasePlayed(t *testing.T) {
	for _, way := range []string{"while playing", "offered track"} {
		t.Run(way, func(t *testing.T) {
			f := newReleasePlays(t, projectorRelease, phoneRelease)
			play := f.ways()[way]
			if got := play(1, projectorRelease); !strings.Contains(got, "File 41") {
				t.Fatalf("first release: %q", got)
			}
			f.downloaded(41)
			if got := play(1, phoneRelease); !strings.Contains(got, "File 42") {
				t.Fatalf("second release: %q", got)
			}
			for _, release := range []string{projectorRelease, phoneRelease} {
				if got := play(1, release); got == "" {
					t.Fatalf("%s again: %q", release, got)
				}
			}
			f.downloaded(41, 42)
			// The files are gone. Each release has had its download.
			f.now = f.now.Add(365 * 24 * time.Hour)
			f.restart()
			for _, release := range []string{projectorRelease, phoneRelease} {
				if got := f.ways()[way](1, release); got != "" {
					t.Fatalf("%s a year later: %q", release, got)
				}
			}
			f.downloaded(41, 42)
		})
	}
}

// One file is the best match for both releases. It is on disk after the first play, and
// the second release keeps its download.
func TestAutomaticStoredFileThatAlsoFitsTheNextRelease(t *testing.T) {
	for _, way := range []string{"while playing", "offered track"} {
		t.Run(way, func(t *testing.T) {
			f := newReleasePlays(t, projectorRelease)
			play := f.ways()[way]
			for _, release := range []string{projectorRelease, phoneRelease} {
				if got := play(1, release); !strings.Contains(got, "File 41") {
					t.Fatalf("%s: %q", release, got)
				}
			}
			f.downloaded(41)
			f.now = f.now.Add(automaticSearchRest)
			if !f.budget.canStartPreparedDownload(t.Context(), 1, film.Key, "de", automaticReleaseOf(phoneRelease, ""), f.now, false) {
				t.Fatal("the stored file cost the second release its download")
			}
		})
	}
}

// A failed file holds back its own release: at every play for a day, and for good after
// the second. The other release has its own tries.
func TestAutomaticTriesAreCountedPerRelease(t *testing.T) {
	for _, way := range []string{"while playing", "offered track"} {
		t.Run(way, func(t *testing.T) {
			f := newReleasePlays(t, projectorRelease)
			f.provider.broken = true
			at := map[string][]int{}
			for hour := range 7 * 24 {
				for release, from := range map[string]int{projectorRelease: 0, phoneRelease: 10} {
					before := len(f.provider.downloads)
					if hour >= from {
						f.ways()[way](1, release)
					}
					if len(f.provider.downloads) != before {
						at[release] = append(at[release], hour)
					}
				}
				f.now = f.now.Add(time.Hour)
			}
			if fmt.Sprint(at[projectorRelease], at[phoneRelease]) != "[0 24] [10 34]" {
				t.Fatalf("asked at the hours %v", at)
			}
		})
	}
}

// The file of the phone's release fails. Later the projector gets that very file as its
// nearest match. From then on the phone has it too, although its release still rests.
func TestAutomaticStoredFileComesBeforeTheReservation(t *testing.T) {
	f := newReleasePlays(t, phoneRelease)
	f.provider.broken = true
	if got := f.play(1, phoneRelease); got != "" {
		t.Fatalf("broken file: %q", got)
	}
	f.provider.broken = false
	if got := f.play(1, phoneRelease); got != "" {
		t.Fatalf("during the rest: %q", got)
	}
	if got := f.play(1, projectorRelease); !strings.Contains(got, "File 41") {
		t.Fatalf("projector: %q", got)
	}
	searches := f.provider.searches
	for range 2 {
		if got := f.play(1, phoneRelease); !strings.Contains(got, "File 41") {
			t.Fatalf("phone: %q", got)
		}
	}
	if f.downloaded(41, 41); f.provider.searches != searches {
		t.Fatalf("%d searches for a stored file", f.provider.searches-searches)
	}
}

// The hash of a release becomes known between two plays. It is the same release.
func TestAutomaticReleaseKeepsItsCountWhenItsHashIsKnown(t *testing.T) {
	f := newReleasePlays(t, projectorRelease)
	f.provider.broken = true
	f.play(1, projectorRelease)
	f.svc.RememberVideoHash(film.Key, projectorRelease, "8e245d9679d31e12", 100)
	f.play(1, projectorRelease)
	f.playOffer(1, projectorRelease)
	f.downloaded(41)
}

// Rows from before counted per title. They go on counting for the release that their
// lookup key names. The others hold back every release until their rest is over, and then
// each release starts its own count.
func TestAutomaticRowsFromBeforeReleases(t *testing.T) {
	const (
		hash = "8e245d9679d31e12"
		// What the versions before wrote for the projector's release and always/normal.
		projectorKey = "50172329df1f78a95c7c9dc57b506f47"
	)
	at := func(cacheRelease string, style string) string {
		return automaticLookupKey(cacheRelease, Preferences{Mode: "always", Style: style})
	}
	if got := at(projectorRelease, "normal"); got != projectorKey {
		t.Fatalf("lookup key %s, want %s", got, projectorKey)
	}
	day, start := 24*time.Hour, time.Date(2026, 12, 24, 18, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name                       string
		status, token, key         string
		anyLanguage                bool // from before languages were stored
		spent, failures            int
		rest                       time.Duration
		projectorTries, phoneTries int           // how often the release may ask from now on
		projectorFirst, phoneFirst time.Duration // and when first
	}{
		{name: "a file for the projector", status: "attached", token: "old", key: projectorKey, spent: 1, failures: 10, rest: day, phoneTries: 2},
		{name: "a file for the projector with its hash", status: "attached", token: "old", key: at(subtitleCacheRelease(projectorRelease, hash), "normal"), spent: 1, failures: 10, rest: day, phoneTries: 2},
		{name: "a file for the projector with other rules", status: "attached", token: "old", key: at(projectorRelease, "sdh"), spent: 1, failures: 10, rest: day, phoneTries: 2},
		{name: "no match for the projector", status: "no_match", token: "old", key: projectorKey, rest: 6 * time.Hour, projectorFirst: 6 * time.Hour, projectorTries: 2, phoneTries: 2},
		{name: "one failure for the projector", status: "error", token: "old", key: projectorKey, spent: 1, failures: 10, rest: day, projectorFirst: day, projectorTries: 1, phoneTries: 2},
		{name: "two failures for the projector", status: "error", token: "old", key: projectorKey, spent: 1, failures: 20, rest: day, phoneTries: 2},
		{name: "a play of the projector's that ended after a failed file", status: "cancelled", token: "old", key: projectorKey, spent: 1, failures: 10, rest: day, projectorFirst: day, projectorTries: 1, phoneTries: 2},
		{name: "a file for an unknown release", status: "attached", token: "old", spent: 1, failures: 10, rest: day, projectorFirst: day, projectorTries: 2, phoneFirst: day, phoneTries: 2},
		{name: "a file for an unknown release, without a rest", status: "attached", token: "old", spent: 1, failures: 10, rest: time.UnixMilli(0).Sub(start), projectorTries: 2, phoneTries: 2},
		{name: "two viewers joined", status: "cancelled", key: projectorKey, spent: 1, failures: 10, rest: day, projectorFirst: day, projectorTries: 2, phoneFirst: day, phoneTries: 2},
		{name: "one failure", status: "error", token: "old", spent: 1, failures: 10, rest: day, projectorFirst: day, projectorTries: 2, phoneFirst: day, phoneTries: 2},
		{name: "one failure, before failures were counted", status: "error", token: "old", spent: 1, rest: 6 * time.Hour, projectorFirst: 6 * time.Hour, projectorTries: 2, phoneFirst: 6 * time.Hour, phoneTries: 2},
		{name: "two failures", status: "error", token: "old", spent: 1, failures: 20, rest: day, projectorFirst: day, projectorTries: 2, phoneFirst: day, phoneTries: 2},
		{name: "refused", status: "quota", token: "old", failures: 1, rest: 20 * time.Hour, projectorFirst: 20 * time.Hour, projectorTries: 2, phoneFirst: 20 * time.Hour, phoneTries: 2},
		{name: "refused three times", status: "quota", token: "old", spent: 1, failures: int(start.Add(-day).Unix())*automaticFirstRefusal + automaticRefusals, rest: day, projectorFirst: day, projectorTries: 2, phoneFirst: day, phoneTries: 2},
		{name: "a file in an unknown language", status: "cancelled", anyLanguage: true, spent: 1, rest: day, projectorFirst: day, projectorTries: 2, phoneFirst: day, phoneTries: 2},
		{name: "a search in an unknown language", status: "cancelled", anyLanguage: true, rest: day, projectorFirst: day, projectorTries: 2, phoneFirst: day, phoneTries: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			budget := NewAutomaticBudget(store.OpenTest(t))
			if _, err := budget.db.ExecContext(t.Context(), `INSERT INTO subtitles_auto_attempts(viewer_id,rating_key,language,token,retry_at,spent,status,lookup_key,failures) VALUES(1,?,?,?,?,?,?,?,?)`,
				int64(film.Key), map[bool]string{false: "de"}[tc.anyLanguage], tc.token, start.Add(tc.rest).UnixMilli(), tc.spent, tc.status, tc.key, tc.failures); err != nil {
				t.Fatal(err)
			}
			for _, r := range []struct {
				release automaticRelease
				tries   int
				first   time.Duration
			}{
				{automaticReleaseOf(projectorRelease, hash), tc.projectorTries, tc.projectorFirst},
				{automaticReleaseOf(phoneRelease, ""), tc.phoneTries, tc.phoneFirst},
			} {
				// Requests with an unknown outcome, at every hour of ten days.
				var asked []time.Duration
				for hour := range 10 * 24 {
					now := start.Add(time.Duration(hour) * time.Hour)
					offered := budget.canStartPreparedDownload(t.Context(), 1, film.Key, "de", r.release, now, false)
					a, ok, err := budget.Begin(t.Context(), 1, film.Key, "de", r.release, now)
					if err != nil || ok != offered {
						t.Fatalf("hour %d: begun %v, offered %v, %v", hour, ok, offered, err)
					}
					if !ok {
						continue
					}
					if spent, err := budget.Spend(t.Context(), a, now, false); err != nil || !spent {
						t.Fatalf("hour %d: spent %v, %v", hour, spent, err)
					}
					asked = append(asked, now.Sub(start))
				}
				if len(asked) != r.tries || r.tries != 0 && asked[0] != r.first {
					t.Fatalf("asked after %v, want %d times from %v", asked, r.tries, r.first)
				}
			}
		})
	}
}

// Two viewers are joined, each with a row of the present kind or from before. The row
// from before holds back every release, but only until its rest is over.
func TestAutomaticBudgetMergeIsPerRelease(t *testing.T) {
	ctx, now := t.Context(), time.Now()
	projector, phone := automaticReleaseOf(projectorRelease, ""), automaticReleaseOf(phoneRelease, "")
	for _, before := range []bool{false, true} {
		t.Run(map[bool]string{false: "present", true: "from before"}[before], func(t *testing.T) {
			b := NewAutomaticBudget(store.OpenTest(t))
			if before {
				if _, err := b.db.ExecContext(ctx, `INSERT INTO subtitles_auto_attempts(viewer_id,rating_key,language,token,retry_at,spent,status) VALUES(1,?,'de','old',?,1,'attached')`, int64(film.Key), now.Add(automaticSearchRest).UnixMilli()); err != nil {
					t.Fatal(err)
				}
			} else if a, ok, err := b.Begin(ctx, 1, film.Key, "de", projector, now); err != nil || !ok {
				t.Fatal(ok, err)
			} else if ok, err := b.Spend(ctx, a, now, false); err != nil || !ok {
				t.Fatal(ok, err)
			} else if err := b.Finish(ctx, a, "attached"); err != nil {
				t.Fatal(err)
			}
			searching := map[string]AutomaticAttempt{}
			for name, release := range map[string]automaticRelease{"projector": projector, "phone": phone} {
				a, ok, err := b.Begin(ctx, 2, film.Key, "de", release, now)
				if err != nil || !ok {
					t.Fatal(name, ok, err)
				}
				searching[name] = a
			}
			tx, err := b.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if err := mergeAutomaticBudget(ctx, tx, 1, 2); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			for name, want := range map[string]bool{"projector": false, "phone": !before} {
				if ok, err := b.Spend(ctx, searching[name], now, false); err != nil || ok != want {
					t.Fatalf("%s: spent %v, want %v, %v", name, ok, want, err)
				}
			}
			if _, ok, err := b.Begin(ctx, 2, film.Key, "de", projector, now.Add(365*24*time.Hour)); err != nil || ok != before {
				t.Fatalf("a year later: begun %v, want %v, %v", ok, before, err)
			}
		})
	}
}
