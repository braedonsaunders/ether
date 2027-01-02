package playback

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/resolver"
)

// newOpenedCopyWorld has one 1080p copy that was played and is known to carry
// the wanted language only because it was opened. Three 2160p copies, whose
// names say no language either, appear afterwards.
func newOpenedCopyWorld(t *testing.T, protocol core.Protocol, mode, language, original, wanted, largeAudio string) *playedCopyWorld {
	t.Helper()
	name := "1080p.WEB-DL.DDP5.1.H.264-A"
	if mode == core.AudioLanguageModeRequired {
		name = "1080p.WEB-DL.MULTi.DDP5.1.H.264-A"
	}
	w := &playedCopyWorld{small: episodeCopy("small", name, 4<<30)}
	small := mkv("small", 4<<30, 58*time.Minute)
	small.Height, small.AudioLanguages = 1080, []string{wanted}
	files := []*fakeRelease{small}
	var larger []core.Release
	for n := range 3 {
		id := fmt.Sprintf("large%d", n)
		larger = append(larger, episodeCopy(id, "2160p.WEB-DL.MULTi.DDP5.1.H.265-"+id, 8<<30))
		file := mkv(id, 8<<30, 58*time.Minute)
		file.Height, file.Codec, file.AudioLanguages = 2160, "hevc", []string{largeAudio}
		files = append(files, file)
	}
	w.ix = &pageIndexer{releases: []core.Release{w.small}, held: map[string]bool{}}
	db := playbackFixtureDB(t, true)
	w.h = newHarness(t, files, nil, func(h *harness, _ *Options) {
		h.db = db
		h.cfg.Quality.Rules = nil
		profile := &h.cfg.Quality.Profiles[0]
		profile.MinHeight, profile.Language, profile.AudioLanguageMode = 1080, language, mode
		w.res = resolver.New(w.ix, keptPlayHealth{}, db, h.cfg, resolver.Options{Now: h.clock.Now})
		h.testResolver = w.res
	})
	t.Cleanup(func() { _ = w.res.Close() })
	w.res.SetProbedMediaPage(w.h.m.CachedReleaseProbeIn, w.h.m.WithReleaseProbePage)
	w.h.m.deps.FetchNZB = w.ix.FetchNZB
	w.h.m.deps.SelectProfile = func(core.ClientCaps, *core.User, string) core.QualityProfile { return w.h.cfg.Quality.Profiles[0] }
	w.h.catalog.titles[epKey].Language = original
	w.caps = defaultCaps("phone")
	if protocol != "" {
		w.caps.Protocol = protocol
	}
	w.caps.MaxHeight = 2160
	w.caps.VideoCodecs = []string{"h264", "hevc"}
	if got := w.play(t); got != "small" {
		t.Fatalf("the first Play took %s", got)
	}
	w.ix.offer(append(larger, w.small)...)
	return w
}

// playOpening is a Play and the larger copies it opened.
func (w *playedCopyWorld) playOpening(t *testing.T) (string, []string) {
	t.Helper()
	w.h.clock.Advance(time.Hour)
	before := w.h.engine.openCount()
	got := w.play(t)
	w.h.engine.mu.Lock()
	defer w.h.engine.mu.Unlock()
	opens := slices.DeleteFunc(slices.Clone(w.h.engine.opens[before:]), func(id string) bool { return id == "small" })
	slices.Sort(opens)
	return got, slices.Compact(opens)
}

var openedCopyModes = []struct{ mode, language, original, wanted, other string }{
	{core.AudioLanguageModeRequired, "en", "ja", "eng", "ger"},
	{core.AudioLanguageModePreferred, "de", "en", "ger", "eng"},
}

// A copy played once does not hold Auto for good, and a Play opens one better
// copy at most before it comes back to it.
func TestOpenedCopyYieldsToOneUncheckedBetterCopyPerPlay(t *testing.T) {
	for _, protocol := range []core.Protocol{"plex", "jellyfin", ""} {
		for _, m := range openedCopyModes {
			t.Run(string(protocol)+"/"+m.mode, func(t *testing.T) {
				w := newOpenedCopyWorld(t, protocol, m.mode, m.language, m.original, m.wanted, m.other)
				w.searchAgain(t)
				var tried []string
				for press := range 4 {
					got, opened := w.playOpening(t)
					if got != "small" || len(opened) > 1 || len(opened) == 1 && slices.Contains(tried, opened[0]) {
						t.Fatalf("press %d took %s after opening %v, having tried %v", press+1, got, opened, tried)
					}
					tried = append(tried, opened...)
				}
				if len(tried) != 3 {
					t.Fatalf("tried %v of the three better copies", tried)
				}
			})
		}
	}
}

// The better copy that proves right is the one played from then on.
func TestUncheckedBetterCopyThatProvesRightIsKept(t *testing.T) {
	for _, m := range openedCopyModes {
		t.Run(m.mode, func(t *testing.T) {
			w := newOpenedCopyWorld(t, "plex", m.mode, m.language, m.original, m.wanted, m.wanted)
			w.searchAgain(t)
			first, _ := w.playOpening(t)
			if first == "small" {
				t.Fatal("no better copy was tried")
			}
			if again, _ := w.playOpening(t); again != first {
				t.Fatalf("took %s, then %s", first, again)
			}
		})
	}
}

// Keep watching stays on its copy, also where no resume record names it, as
// for an add-on, debrid or library source.
func TestHalfWatchedTitleIsNotGambledWithout(t *testing.T) {
	for _, m := range openedCopyModes {
		t.Run(m.mode, func(t *testing.T) {
			w := newOpenedCopyWorld(t, "plex", m.mode, m.language, m.original, m.wanted, m.wanted)
			w.h.state.set(owner.ID, epKey, 20*time.Minute)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			if err := w.h.m.waitResumeProducers(ctx); err != nil {
				t.Fatal(err)
			}
			if err := w.h.m.resume.delete(ctx, owner.ID, epKey); err != nil {
				t.Fatal(err)
			}
			w.searchAgain(t)
			if !w.h.m.ResumeInProgress(ctx, owner.ID, epKey) {
				t.Fatal("the title is not half watched")
			}
			if got, opened := w.playOpening(t); got != "small" || len(opened) != 0 {
				t.Fatalf("took %s after opening %v", got, opened)
			}
		})
	}
}
