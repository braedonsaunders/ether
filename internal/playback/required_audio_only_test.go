package playback

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/resolver"
)

// A profile that requires a language plays it or says that there is none. A
// MULTi copy's languages are known only once it is open, so that is where the
// wrong one has to be refused. "Preferred" still falls back to it.
func TestRequiredAudioNeverPlaysAnotherLanguage(t *testing.T) {
	for _, tc := range []struct {
		name, mode string
		audio      []string
		plays      string
	}{
		{"required, none has it", core.AudioLanguageModeRequired, []string{"fre", "eng"}, ""},
		{"required, none of four has it", core.AudioLanguageModeRequired, []string{"fre", "eng", "spa", "ita"}, ""},
		{"required, tracks name no language", core.AudioLanguageModeRequired, []string{"und"}, "a"},
		{"required, the second has it", core.AudioLanguageModeRequired, []string{"fre", "ger"}, "b"},
		{"preferred, none has it", core.AudioLanguageModePreferred, []string{"fre", "eng"}, "any"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ix := &pageIndexer{held: map[string]bool{}}
			var files []*fakeRelease
			for i, audio := range tc.audio {
				id := string(rune('a' + i))
				ix.releases = append(ix.releases, episodeCopy(id, "1080p.WEB-DL.MULTi.DDP5.1.H.264-"+id, 8<<30-int64(i)<<20))
				file := mkv(id, 8<<30-int64(i)<<20, 58*time.Minute)
				file.AudioLanguages = []string{audio}
				files = append(files, file)
			}
			db := playbackFixtureDB(t, true)
			var res *resolver.Service
			h := newHarness(t, files, nil, func(h *harness, _ *Options) {
				h.db = db
				h.cfg.Quality.Rules = nil
				profile := &h.cfg.Quality.Profiles[0]
				profile.Language, profile.AudioLanguageMode = "german", tc.mode
				res = resolver.New(ix, keptPlayHealth{}, db, h.cfg, resolver.Options{Now: h.clock.Now})
				h.testResolver = res
			})
			t.Cleanup(func() { _ = res.Close() })
			h.m.deps.FetchNZB = ix.FetchNZB
			h.m.deps.SelectProfile = func(core.ClientCaps, *core.User, string) core.QualityProfile { return h.cfg.Quality.Profiles[0] }
			h.catalog.titles[epKey].Language = "en"
			ctx, cancel := context.WithTimeout(core.WithExplicitPlay(t.Context()), 30*time.Second)
			defer cancel()
			ps, err := h.m.Prepare(ctx, owner, epKey, defaultCaps("tv"))
			if tc.plays == "" {
				var missing *core.RequiredAudioLanguageError
				if !errors.As(err, &missing) {
					if ps != nil {
						t.Fatalf("played %s", ps.Resolution.Release.Name)
					}
					t.Fatalf("Play: %v, want the missing language", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Play: %v", err)
			}
			if got := ps.Resolution.Release.ID; tc.plays != "any" && got != tc.plays {
				t.Fatalf("played %s, want %s", got, tc.plays)
			}
			h.m.Stop(ps.ID)
		})
	}
}
