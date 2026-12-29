package match

import (
	"context"
	"fmt"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/resolver"
)

// An Extended copy gives way to a better Extended one and to no other, by a person's
// search, by a feed and by a pack that is there. The comparison is the real one.
func TestUpgradeOfAnExtendedCopy(t *testing.T) {
	compare := func(t *testing.T) func(*core.Title, string, core.KeepCopy, core.KeepCopy) (core.KeepComparison, error) {
		cfg := config.Defaults(t.TempDir())
		cfg.Quality.Profiles = append(cfg.Quality.Profiles, core.QualityProfile{Name: "HD", MaxHeight: 1080})
		s := resolver.New(nil, nil, nil, cfg, resolver.Options{})
		t.Cleanup(func() { s.Close() })
		return s.CompareForKeep
	}
	t.Run("only the file is Extended", func(t *testing.T) {
		w := newUpWorld(t, upTorrent(1, 1080))
		w.Better = compare(t)
		w.account.Files = func(_ context.Context, item, _ string) ([]debrid.KeepFile, error) {
			return []debrid.KeepFile{{Path: "Signal.S01E02.EXTENDED.mkv", Size: w.size, Selected: true}}, nil
		}
		w.run(w.press())
		if w.binding().HoldID != w.was.HoldID || len(w.adds) == 0 {
			t.Errorf("replaced %v, added %v", w.binding().HoldID != w.was.HoldID, w.adds)
		}
	})
	for _, same := range []bool{false, true} {
		cut := map[bool]string{true: "EXTENDED."}[same]
		for _, fed := range []bool{false, true} {
			t.Run(fmt.Sprintf("same cut %v, by a feed %v", same, fed), func(t *testing.T) {
				row := upTorrent(1, 1080)
				row.Name = "Signal.S01E02." + cut + "1080p.WEB-DL.H264-G1"
				w := newUpWorld(t, row)
				w.exec(`UPDATE keep_holds SET name='Signal.S01E02.EXTENDED.720p.WEB-DL.H264-OLD'`)
				w.exec(`UPDATE keep_bindings SET release_name=''`)
				w.Better = compare(t)
				j := w.press
				if fed {
					j = func() keep.Job { return w.offer(row) }
				}
				w.run(j())
				if bound := w.binding().HoldID != w.was.HoldID; bound != same || (len(w.adds) > 0) != same {
					t.Errorf("replaced %v, added %v", bound, w.adds)
				}
			})
		}
		t.Run(fmt.Sprintf("same cut %v, by a pack", same), func(t *testing.T) {
			w := betterShow(t, 4)
			must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_holds SET name=? WHERE content_key<>?`, "Signal.S01.EXTENDED.720p.WEB-DL.H264-OLD", fixtureHash))
			must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_holds SET name=? WHERE content_key=?`, "Signal.S01."+cut+"1080p.WEB-DL.H264-NEW", fixtureHash))
			w.Better = compare(t)
			got, err := w.improve(4)
			if want := map[bool]int{true: 3}[same]; err != nil || count(got, keep.FilledBound) != want {
				t.Error(got, err)
			}
		})
	}
}
