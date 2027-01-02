package match

import (
	"context"
	"fmt"
	"log/slog"
	"testing"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/store"
)

func signalTitle(_ context.Context, key core.RatingKey) (*core.Title, error) {
	title := epTitle(key)
	title.ShowTitle = "Signal"
	return title, nil
}

func folderCatalogue(t *testing.T) ShowLookup {
	t.Helper()
	c := must(catalog.New(store.OpenTest(t), nil, config.Catalog{}, slog.New(slog.DiscardHandler)))
	for i, name := range []string{"The Specials", "1984", "The English", "1883", "Hotel", "Harbour Lights", "Extras", "OVA", "Movies", "Doctor Who", "Signal USA", "Deutsch", "NCIS", "NCIS Los Angeles", "Star Trek", "Star Trek Discovery"} {
		check(t, c.UpsertTitle(t.Context(), core.Title{Key: core.ShowKey(int64(100 + i)), Type: core.TypeShow, Title: name}, false))
	}
	return c.OtherShowNamed
}

// Beta is the ordinary choice with no folder check. A protected name or
// a missing sibling must cost no catalogue read, even on a catalogue hit.
func TestFolderNames(t *testing.T) {
	lookup := folderCatalogue(t)
	const (
		take   = "take"
		skip   = "skip"
		refuse = "other show"
		ahs    = "American Horror Story"
		both   = "Signal S01 + Harbour Lights S01/"
		one    = ahs + " S01-S08/"
	)
	for _, tc := range []struct {
		beside, folder                string
		beta, want                    string
		show, season, release, prefix string
		number, episode               int
		special, exact                bool
		alias, target, pack           string
		ask                           string
	}{
		{beside: "Signal", folder: "Harbour Lights", beta: take, want: refuse, ask: "Harbour Lights"},
		{beside: "Signal/Season 1", folder: "Harbour Lights/Season 1", season: "Season 1", beta: take, want: refuse, ask: "Harbour Lights"},
		{beside: "Signal/Season 01", folder: "Harbour Lights/Season 01", season: "Season 1", beta: take, want: refuse, ask: "Harbour Lights"},
		{beside: "Signal/S01", folder: "Harbour Lights/S01", season: "Season 1", beta: take, want: refuse, ask: "Harbour Lights"},
		{beside: "Signal/Staffel 1", folder: "Harbour Lights/Staffel 1", season: "Season 1", beta: take, want: refuse, ask: "Harbour Lights"},
		{beside: "Signal/Seizoen 1", folder: "Harbour Lights/Seizoen 1", season: "Seizoen 1", beta: take, want: refuse, ask: "Harbour Lights"},
		{beside: "Signal/Season One", folder: "Harbour Lights/Season One", season: "Season One", beta: take, want: refuse, ask: "Harbour Lights"},
		{beside: "Signal Season 1", folder: "Harbour Lights Season 1", season: "Season 1", beta: take, want: refuse, ask: "Harbour Lights"},
		{beside: "Signal (2019) Season 1 1080p", folder: "Harbour Lights (2019) Season 1 1080p", season: "Season 1", beta: take, want: refuse, ask: "Harbour Lights"},
		{beside: "Signal S01", folder: "Harbour Lights S01", season: "Season 1", beta: take, want: refuse, ask: "Harbour Lights"},
		{beside: "Drama Pack Season 1/Signal", folder: "Drama Pack Season 1/Harbour Lights", season: "Season 1", beta: take, want: refuse, ask: "Harbour Lights"},
		{beside: "Pack Season 1/Signal", folder: "Pack Season 1/Harbour Lights", season: "Season 1", beta: take, want: refuse, ask: "Harbour Lights"},
		{beside: "NCIS", folder: "NCIS Los Angeles", show: "NCIS", beta: take, want: refuse, ask: "NCIS Los Angeles"},
		{beside: "NCIS Los Angeles", folder: "NCIS", show: "NCIS Los Angeles", beta: take, want: refuse, ask: "NCIS"},
		{beside: "Star Trek", folder: "Star Trek Discovery", show: "Star Trek", beta: take, want: refuse, ask: "Star Trek Discovery"},
		{beside: "Star Trek Discovery", folder: "Star Trek", show: "Star Trek Discovery", beta: take, want: refuse, ask: "Star Trek"},
		{beside: "Signal", folder: "01. Harbour Lights", beta: take, want: refuse, ask: "Harbour Lights"},
		{beside: "Signal", folder: "Harbour Lights (2019)", beta: take, want: refuse, ask: "Harbour Lights"},
		{beside: "Signal", folder: "[Grp] Harbour Lights [01-12][1080p]", beta: take, want: take, ask: "Harbour Lights 01-12"},
		{beside: "Unknown Show", folder: "Harbour Lights", beta: take, want: take},
		{beside: "Signal", folder: "Harbour Lights/Das Zeichen", alias: "Das Zeichen", beta: take, want: take},
		{beside: "Signal/Das Zeichen", folder: "Signal/Harbour Lights", alias: "Das Zeichen", beta: take, want: take},
		{beside: both + "Signal", folder: both + "Harbour Lights", beta: take, want: refuse, ask: "Harbour Lights"},
		{beside: "Signal and Harbour Lights/Signal", folder: "Signal and Harbour Lights/Harbour Lights", beta: take, want: refuse, ask: "Harbour Lights"},
		{beside: one + ahs + " S01", folder: one + "Hotel", show: ahs, season: "Season 5", number: 5, episode: 1, beta: take, want: take},
		// Without the parent or a season name, Hotel is indistinguishable from another show.
		{beside: ahs + " S01", folder: "Hotel", show: ahs, season: "Season 5", number: 5, episode: 1, beta: take, want: refuse, ask: "Hotel"},
		{beside: ahs + " S01", folder: "Hotel", show: ahs, season: "Hotel", number: 5, episode: 1, beta: take, want: take},
		{beside: ahs + " S01", folder: "Hotel", show: ahs, season: ahs + ": Hotel", number: 5, episode: 1, beta: take, want: take},
		{beside: ahs + " S01", folder: "1984", show: ahs, season: "1984", number: 9, beta: take, want: take},
		{beside: "Signal S01", folder: "Specials", special: true, season: "Specials", release: "Signal.S00-S02", episode: 1, beta: take, want: take},
		{beside: "Signal", folder: "Specials", special: true, beta: take, want: take},
		{beside: "Signal", folder: "OVA", special: true, beta: take, want: take},
		{beside: "Signal", folder: "Extras", special: true, beta: skip, want: skip},
		{beside: "Signal", folder: "Extras", special: true, exact: true, beta: take, want: take},
		{beside: "Signal", folder: "Season 1", beta: take, want: take},
		{beside: "Signal", folder: "Season 2", beta: take, want: take},
		{beside: "Signal", folder: "Staffel 2", beta: take, want: take},
		{beside: "Signal", folder: "S02", number: 2, beta: take, want: take},
		{beside: "Signal", folder: "Movies", beta: take, want: take},
		{beside: "Signal", folder: "English", beta: take, want: take},
		{beside: "Signal", folder: "Deutsch", beta: take, want: take},
		{beside: "1883", folder: "English", show: "1883", prefix: "1883.", beta: take, want: take},
		{beside: "Signal", folder: "Harbour Lights", pack: "1883", prefix: "1883.", beta: take, want: refuse, ask: "Harbour Lights"},
		{beside: "Signal", folder: "1883 S01", beta: take, want: take},
		{beside: "Signal", folder: "Extras S01", beta: take, want: take},
		{beside: "Signal", folder: "Harbour Lights/Season 1", season: "Season 1", beta: take, want: refuse, ask: "Harbour Lights"},
		{beside: "Signal", folder: "Harbour Lights", alias: "Harbour Lights", beta: take, want: take},
		{beside: "Signal", folder: "Harbour Lights", target: "Harbour Lights", beta: take, want: take},
		{beside: "Signal", folder: "Harbour Lights", pack: "Harbour Lights", beta: take, want: take},
		{beside: "Signal", folder: "Harbour Lights", release: "Harbour Lights S01", beta: take, want: take},
		{beside: "Signal", folder: "Doctor Who", show: "Doctor Who (2005)", alias: "Signal", release: "Signal S01", beta: take, want: take},
		{beside: "Beacon", folder: "Signal (USA)", show: "Signal (US)", alias: "Beacon", beta: take, want: take},
		{beside: "Specials", folder: "Harbour Lights", season: "Specials", beta: take, want: take},
		{beside: "English", folder: "Harbour Lights", target: "English", beta: take, want: take},
		{beside: "1883", folder: "Harbour Lights", show: "1883", beta: take, want: take},
		{beside: "Beacon", folder: "Harbour Lights", pack: "Beacon", beta: take, want: take},
		{beside: "Signal", folder: "Unknown Show", beta: take, want: take, ask: "Unknown Show"},
	} {
		t.Run(tc.beside+"/"+tc.folder, func(t *testing.T) {
			if tc.show == "" {
				tc.show = "Signal"
			}
			if tc.release == "" {
				tc.release = tc.show + " S00-S09"
			}
			if !tc.special && tc.number == 0 {
				tc.number = 1
			}
			if tc.episode == 0 {
				tc.episode = 4
			}
			title := &core.Title{Type: core.TypeEpisode, ShowKey: core.ShowKey(2), ShowTitle: tc.show, SeasonTitle: tc.season, Season: tc.number, Episode: tc.episode, ShowAlternativeTitles: []string{tc.alias}}
			target := &core.ReleaseTarget{Season: tc.number, Episode: tc.episode, ShowTitles: []string{tc.target}}
			if tc.pack != "" {
				target.PackTitles = []string{tc.pack}
			}
			r := core.Release{Name: tc.release, Target: target}
			candidate := fmt.Sprintf("%s/%sS%02dE%02d.mkv", tc.folder, tc.prefix, tc.number, tc.episode)
			if tc.exact {
				target.ExactFile = candidate
			}
			files := []debrid.File{{Path: tc.beside + "/S01E02.mkv", Size: 1 << 30}, {Path: candidate, Size: 1 << 30}}
			if tc.special && tc.season != "" {
				files = append(files, debrid.File{Path: "Signal S02/S02E01.mkv", Size: 1 << 30})
			}
			choose := func(other debrid.OtherShow) string {
				f, err := debrid.KeepChoose(files, r, title, other)
				switch {
				case debrid.KeepOtherShow(err):
					return refuse
				case err != nil:
					return skip
				case f.Path != candidate:
					t.Fatalf("chose %q", f.Path)
				}
				return take
			}
			if got := choose(nil); got != tc.beta {
				t.Fatalf("beta: %q, want %q", got, tc.beta)
			}
			asked := ""
			got := choose(func(show core.RatingKey, name string) bool {
				asked = name
				return must(lookup(t.Context(), show, name))
			})
			if got != tc.want || asked != tc.ask {
				t.Errorf("got %q, lookup %q, want %q, lookup %q", got, asked, tc.want, tc.ask)
			}
		})
	}
}
