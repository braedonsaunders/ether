package overlays

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/overlays/landscapelook"
	"github.com/braedonsaunders/ether/internal/ratings"
	"github.com/braedonsaunders/ether/internal/store"
)

// The badge shows the first fact, in the design's order, that is true of the
// title. A page's facts are read at once.
func TestBadgeTakesTheFirstTrueFact(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	dune := core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Dune", Released: now.AddDate(0, 0, -9)}
	runner := core.Title{Key: core.MovieKey(2), Type: core.TypeMovie, Title: "Blade Runner 2049", Released: now.AddDate(-9, 0, 0)}
	andor := core.Title{Key: core.ShowKey(3), Type: core.TypeShow, Title: "Andor", Status: "Ended", Released: now.AddDate(-4, 0, 0)}
	quiet := core.Title{Key: core.ShowKey(4), Type: core.TypeShow, Title: "Quiet", Status: "Ended", PosterBrand: &core.PosterBrand{Name: "HBO"}, Released: now.AddDate(-4, 0, 0)}
	reads := 0
	s := New(nil, Options{
		Now: func() time.Time { return now },
		Highlights: func(_ context.Context, titles []core.Title) map[core.RatingKey]Highlight {
			reads++
			return map[core.RatingKey]Highlight{
				dune.Key:   {TrendRank: 3, Maker: "Denis Villeneuve"},
				runner.Key: {Maker: "Denis Villeneuve"},
				andor.Key:  {Maker: "Tony Gilroy", Award: "emmy_nominee"},
			}
		},
	})
	cfg := normalizeSettings(Settings{
		Enabled: true, Status: true, RibbonShape: RibbonShapeNotch, RibbonTrigger: RibbonTriggerAutomatic,
		Layers: &DesignLayers{Facts: highlightFacts},
		Canvas: &CanvasDesign{LandscapeLook: &landscapelook.Settings{Badge: "on", BadgeFacts: []string{"maker", "network"}}},
	})
	ctx := s.withHighlights(context.Background(), cfg, []core.Title{dune, runner, andor, quiet})
	label := func(cfg Settings, title core.Title, lang string) string {
		got := s.presentation(ctx, nil, &title, cfg, lang).Elements.StatusLabels
		if len(got) != 1 {
			t.Fatalf("%s: labels %q", title.Title, got)
		}
		return got[0]
	}
	for _, tc := range []struct {
		title            core.Title
		lang, tall, wide string
	}{
		{dune, "en", "#3 Today", "D. Villeneuve"},
		{dune, "de", "Heute Platz 3", "D. Villeneuve"},
		{runner, "en", "D. Villeneuve", "D. Villeneuve"},
		{andor, "en", "Emmy Nominee", "Tony Gilroy"},
		{quiet, "en", "HBO", "HBO"},
	} {
		if got := label(cfg, tc.title, tc.lang); got != tc.tall {
			t.Errorf("%s poster in %s: %q, want %q", tc.title.Title, tc.lang, got, tc.tall)
		}
		if got := label(cfg.forLandscape(), tc.title, tc.lang); got != tc.wide {
			t.Errorf("%s wide card in %s: %q, want %q", tc.title.Title, tc.lang, got, tc.wide)
		}
	}
	if reads != 1 {
		t.Errorf("a page of titles was read %d times", reads)
	}

	// A ribbon without such a list stays with new and leaving titles.
	plain := cfg
	plain.Layers = nil
	if got := label(plain, dune, "en"); got != "New Release" {
		t.Errorf("automatic ribbon: %q", got)
	}
}

func TestShortNameFitsABadge(t *testing.T) {
	for name, want := range map[string]string{
		"Denis Villeneuve":     "D. Villeneuve",
		"Guillermo del Toro":   "G. del Toro",
		"Christopher Nolan":    "C. Nolan",
		"Robert Downey Jr.":    "R. Downey Jr.",
		"Bong Joon Ho":         "Bong Joon Ho",
		"Greta Gerwig":         "Greta Gerwig",
		"Francis Ford Coppola": "F. Coppola",
		"Андрей Звягинцев Петров": "Андрей Звягинцев Петров",
		"Prince": "Prince",
	} {
		if got := shortName(name); got != want {
			t.Errorf("shortName(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestPosterAwardDemandFollowsTheCardDesign(t *testing.T) {
	db := store.OpenTest(t)
	r := ratings.New(db, ratings.Options{})
	if err := r.SaveSettings(t.Context(), ratings.Settings{Enabled: true, Provider: "omdb", APIKey: "k", CacheHours: 168}); err != nil {
		t.Fatal(err)
	}
	s := New(db, Options{Ratings: r})
	defer s.Close()
	title := core.Title{Key: core.ShowKey(1), Type: core.TypeShow, IDs: core.IDs{IMDB: "tt0000001"}}
	design := Settings{
		Enabled: true, Status: true, RibbonShape: RibbonShapeNotch, RibbonTrigger: RibbonTriggerAutomatic,
		Layers: &DesignLayers{Facts: []string{factMaker}},
		Canvas: &CanvasDesign{LandscapeLook: &landscapelook.Settings{Badge: "on", BadgeFacts: []string{factNominee}}},
	}
	ctx := context.WithValue(t.Context(), previewSettingsKey{}, design)
	ctx, err := s.WithTitlePage(ctx, nil, []core.Title{title})
	if err != nil {
		t.Fatal(err)
	}
	if s.NeedsPosterRating(ctx, &title) || s.NeedsPosterAward(ctx, &title, false) || !s.NeedsPosterAward(ctx, &title, true) {
		t.Fatal("only the wide card has an award layer, and neither card shows scores")
	}
}

func TestImportedSashFacts(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	past, future, old := now.AddDate(0, 0, -3), now.AddDate(0, 0, 3), now.AddDate(0, 0, -15)
	var unknown time.Time
	movie, show := core.Title{Type: core.TypeMovie}, core.Title{Type: core.TypeShow}
	complete := core.SashSeason{Number: 1, Expected: 3, Episodes: 3, FirstNumber: 1, LastNumber: 3, Aired: 3, LastAired: past, Premiere: old}
	for _, tc := range []struct {
		fact, want string
		title      core.Title
		facts      Facts
		neighbor   func(*core.Title, *Facts)
	}{
		{factTrendingBroad, "#41 Today", movie, Facts{Highlight: Highlight{TrendRank: 41}}, func(_ *core.Title, f *Facts) { f.Highlight.TrendRank = 40 }},
		{factMetacritic, "Critics’ Pick", movie, Facts{sash: SashEvidence{Metacritic: 81}}, func(_ *core.Title, f *Facts) { f.sash.Metacritic = 80 }},
		{factStudio, "Blumhouse Productions", core.Title{Type: core.TypeMovie, Studios: []string{"Universal Pictures", "Blumhouse Productions"}}, Facts{}, func(t *core.Title, _ *Facts) { t.Studios = []string{"Universal Pictures"} }},
		{factKnownCast, "M. YEOH", movie, Facts{sash: SashEvidence{FirstCast: "MICHELLE YEOH"}}, func(_ *core.Title, f *Facts) { f.sash.FirstCast = "A Local Actor" }},
		{factForeign, "Foreign Language", core.Title{Type: core.TypeMovie, Language: "fr"}, Facts{}, func(t *core.Title, _ *Facts) { t.Language = "en" }},
		{factAnimeForeign, "Foreign Language", core.Title{Type: core.TypeShow, Language: "ja", Genres: []string{"Animation"}}, Facts{}, func(t *core.Title, _ *Facts) { t.Genres = nil }},
		{factTrueStory, "True Story", core.Title{Type: core.TypeMovie, Keywords: []string{"based on true story"}}, Facts{}, func(t *core.Title, _ *Facts) { t.Keywords = nil }},
		{factCult, "Cult Classic", core.Title{Type: core.TypeMovie, Keywords: []string{"cult film"}}, Facts{}, func(t *core.Title, _ *Facts) { t.Keywords = []string{"cult"} }},
		{factShortFilm, "Short Film", core.Title{Type: core.TypeMovie, Runtime: 40 * time.Minute}, Facts{}, func(t *core.Title, _ *Facts) { t.Runtime += time.Minute }},
		{factMiniSeries, "Miniseries", core.Title{Type: core.TypeShow, Keywords: []string{"miniseries"}}, Facts{sash: SashEvidence{Seasons: []core.SashSeason{complete}}}, func(t *core.Title, _ *Facts) { t.Keywords = nil }},
		{factBingeReady, "Binge Ready", core.Title{Type: core.TypeShow, Status: "Ended"}, Facts{sash: SashEvidence{Seasons: []core.SashSeason{complete}}}, func(_ *core.Title, f *Facts) { f.sash.Seasons[0].Aired-- }},
		{factSeasonFinale, "Season Finale", show, Facts{sash: SashEvidence{Seasons: []core.SashSeason{complete}}}, func(_ *core.Title, f *Facts) { f.sash.Seasons[0].LastAired = old }},
		{factCinema, "In Cinemas", core.Title{Type: core.TypeMovie, CinemaReleased: past}, Facts{}, func(t *core.Title, _ *Facts) { t.HomeVideoReleased = past }},
		{factStreaming, "Streaming", movie, Facts{sash: SashEvidence{Home: core.SashHomeDates{Digital: past}}}, func(_ *core.Title, f *Facts) { f.sash.Home.Digital = future }},
		{factPhysical, "On Disc", movie, Facts{sash: SashEvidence{Home: core.SashHomeDates{Physical: past}}}, func(_ *core.Title, f *Facts) { f.sash.Home.Physical = future }},
		{factProduction, "In production", core.Title{Type: core.TypeMovie, Status: "In Production"}, Facts{}, func(t *core.Title, _ *Facts) { t.Released = past }},
		{factRecentFilm, "New Release", core.Title{Type: core.TypeMovie, CinemaReleased: past}, Facts{}, func(t *core.Title, _ *Facts) { t.CinemaReleased = old }},
		{factJustAdded, "Just Added", movie, Facts{sash: SashEvidence{Home: core.SashHomeDates{Digital: past}}}, func(_ *core.Title, f *Facts) { f.sash.Home.Digital = old }},
		{factSeasonStart, "New Season", show, Facts{sash: SashEvidence{Seasons: []core.SashSeason{{Number: 2, Premiere: future}}}}, func(_ *core.Title, f *Facts) { f.sash.Seasons[0].Number = 1 }},
		{factReturning, "Returning", show, Facts{sash: SashEvidence{Seasons: []core.SashSeason{{Number: 1, NextNonPremiere: future}}}}, func(_ *core.Title, f *Facts) { f.sash.Seasons[0].NextNonPremiere = unknown }},
		{factAiring, "Airing", core.Title{Type: core.TypeShow, LastAirDate: past}, Facts{}, func(t *core.Title, _ *Facts) { t.LastAirDate = old }},
		{factRenewed, "Renewed", core.Title{Type: core.TypeShow, Status: "Returning Series"}, Facts{sash: SashEvidence{Seasons: []core.SashSeason{complete, {Number: 2}}}}, func(_ *core.Title, f *Facts) { f.sash.Seasons = f.sash.Seasons[:1] }},
		{factPremiere, "Premiere", core.Title{Type: core.TypeShow, Released: past}, Facts{}, func(t *core.Title, _ *Facts) { t.Released = old }},
		{factCancelled, "Canceled", core.Title{Type: core.TypeShow, Status: "Canceled"}, Facts{}, func(t *core.Title, _ *Facts) { t.Status = "Ended" }},
		{factEnded, "Ended", core.Title{Type: core.TypeShow, Status: "Ended"}, Facts{}, func(t *core.Title, _ *Facts) { t.Status = "Canceled" }},
	} {
		t.Run(tc.fact, func(t *testing.T) {
			if got := factLabel(tc.fact, &tc.title, tc.facts, now, "en"); got != tc.want {
				t.Errorf("label = %q, want %q", got, tc.want)
			}
			tc.neighbor(&tc.title, &tc.facts)
			if got := factLabel(tc.fact, &tc.title, tc.facts, now, "en"); got != "" {
				t.Errorf("neighbor label = %q, want no badge", got)
			}
		})
	}
}

func TestImportedDirectorBadgeUsesEtherList(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	title := core.Title{Type: core.TypeMovie, Language: "fr"}
	for _, tc := range []struct {
		first, maker, fact, label string
	}{
		{factKnownMaker, "ANG LÉE", factKnownMaker, "ANG LÉE"},
		{factKnownMaker, "A Local Director", factForeign, "Foreign Language"},
		{factMaker, "A Local Director", factMaker, "A. Director"},
	} {
		f := Facts{Highlight: Highlight{Maker: tc.maker}}
		fact, label := highlight([]string{tc.first, factForeign}, &title, f, now, "en")
		if fact != tc.fact || label != tc.label {
			t.Errorf("maker %q with %q: %q %q, want %q %q", tc.maker, tc.first, fact, label, tc.fact, tc.label)
		}
	}
}

func TestImportedWinBadgesUseBestPictureAndSeparateGlobeWins(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	old := core.Title{Type: core.TypeMovie, Year: 2018, Language: "fr"}
	for _, tc := range []struct {
		facts        []string
		title        core.Title
		cached       string
		winner, want string
	}{
		{[]string{factPictureWin}, core.Title{Type: core.TypeMovie, Year: 2019, IDs: core.IDs{IMDB: "tt6751668"}}, "", factPictureWin, "Oscar Winner"},
		{[]string{factPictureWin}, core.Title{Type: core.TypeMovie, Year: 2019, IDs: core.IDs{TMDB: 496243}}, "", factPictureWin, "Oscar Winner"},
		{[]string{factPictureWin, factGlobeWin, factForeign}, old, "oscar_winner", factForeign, "Foreign Language"},
		{[]string{factPictureWin}, core.Title{Type: core.TypeMovie, Year: 2026}, "oscar_winner", factPictureWin, "Oscar Winner"},
		{[]string{factPictureWin}, core.Title{Type: core.TypeShow}, "emmy_winner", factPictureWin, "Emmy Winner"},
		{[]string{factPictureWin, factGlobeWin}, old, "globe_winner", factGlobeWin, "Globe Winner"},
		{[]string{factAward}, old, "oscar_winner", factAward, "Oscar Winner"},
	} {
		f := Facts{Highlight: Highlight{Award: tc.cached}}
		if fact, label := highlight(tc.facts, &tc.title, f, now, "en"); fact != tc.winner || label != tc.want {
			t.Errorf("%v for %+v with %q = %q %q, want %q %q", tc.facts, tc.title.IDs, tc.cached, fact, label, tc.winner, tc.want)
		}
	}
}

func TestBestPictureCatalogueHasOneEntryPerCeremony(t *testing.T) {
	rows := 0
	for line := range strings.SplitSeq(bestPictureData, "\n") {
		if strings.HasPrefix(line, "tt") {
			rows++
		}
	}
	if rows != 97 || len(bestPictureIMDb) != rows || len(bestPictureTMDB) != rows {
		t.Fatalf("Best Picture catalogue has %d rows, %d unique IMDb IDs and %d unique TMDB IDs", rows, len(bestPictureIMDb), len(bestPictureTMDB))
	}
}
