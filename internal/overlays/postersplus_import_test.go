package overlays

import (
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/go-chi/chi/v5"
)

func TestPostersPlusTypedTitleFonts(t *testing.T) {
	got, err := readPostersPlusDesign(strings.NewReader("shape=portrait&hide_genre=1"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := normalizeSettings(ApplyOverride(Settings{Enabled: true}, got.Design))
	if cfg.Layers.TitleText.Font != "bebasneue" || !cfg.Layers.TitleText.GenreFont {
		t.Fatalf("saved style must retain the older font alongside the import flag: %+v", cfg.Layers.TitleText)
	}
	for _, row := range []struct {
		genres    []string
		font      string
		pitch     float64
		uppercase bool
	}{
		{[]string{"Fantasy"}, "bebasneue", 0, true},
		{[]string{"Animation"}, "pacifico", 100, false},
		{[]string{"War & Politics"}, "oswald", 94, false},
		{[]string{"Comedy", "Romance"}, "playfairdisplay", 89, false},
		{[]string{"Thriller"}, "creepster", 90, true},
		{[]string{"Kids"}, "librebaskerville", 84, false},
	} {
		t.Run(strings.Join(row.genres, "+"), func(t *testing.T) {
			title := core.Title{Type: core.TypeMovie, Title: "The Quiet Harbour", Genres: row.genres}
			plan := posterPlan(&title, cfg, time.Time{}, Facts{}, nil, nil, nil, "en")
			style := cfg.Layers.TitleText.forGenre(plan.Elements.TitleGenre)
			if plan.Elements.Genre != "" || style.Font != row.font || style.Uppercase != row.uppercase || style.referencePitch != row.pitch {
				t.Fatalf("hidden genre %q, typed style %+v", plan.Elements.Genre, style)
			}
			if _, err := renderTitleText(title.Title, style, image.Rect(0, 0, 500, 750)); err != nil {
				t.Fatal(err)
			}
			wide := posterPlan(&title, cfg.forLandscape(), time.Time{}, Facts{}, nil, nil, nil, "en")
			if wide.Elements.TitleGenre != "" {
				t.Fatalf("wide card selected title genre %q", wide.Elements.TitleGenre)
			}
		})
	}
	own := defaultTitleTextStyle()
	if own.forGenre("Horror") != own {
		t.Fatal("genre changed a native title style")
	}
}

func TestPostersPlusTitleUsesOneFontForAllLetters(t *testing.T) {
	latin, err := unicodeTitleFont()
	if err != nil {
		t.Fatal(err)
	}
	japanese, err := japaneseTitleFont()
	if err != nil {
		t.Fatal(err)
	}
	// Pacifico has Ω as a maths sign but no λ, and Creepster lacks Japanese. The Latin letters
	// must use the same fallback as the other letters in each title.
	pacifico, err := titleFont("pacifico", "Harbour λ")
	if err != nil || pacifico != latin {
		t.Fatalf("Greek title did not fall back to Noto Sans: %v", err)
	}
	creepster, err := titleFont("creepster", "HARBOUR 日本")
	if err != nil || creepster != japanese {
		t.Fatalf("Japanese title did not fall back to Noto Sans JP: %v", err)
	}
}

func TestPostersPlusDramaLeavesRoomForTheQ(t *testing.T) {
	style := defaultTitleTextStyle()
	style.GenreFont, style.Height, style.Bottom = true, logoDefaultCapHeight, .28
	bounds := image.Rect(0, 0, 500, 750)
	sprite, err := renderTitleText("The Quiet Harbour", style.forGenre("Drama"), bounds)
	if err != nil {
		t.Fatal(err)
	}
	var starts, ends []int
	var previousInk bool
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		ink := false
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			if sprite.RGBAAt(x, y).R >= 128 {
				ink = true
				break
			}
		}
		if ink && !previousInk {
			starts = append(starts, y)
		} else if !ink && previousInk {
			ends = append(ends, y)
		}
		previousInk = ink
	}
	if len(starts) != 2 || len(ends) != 2 || starts[1]-ends[0] < 8 {
		t.Fatalf("expected two text lines separated below the Q: starts %v, ends %v", starts, ends)
	}
	if pitch := starts[1] - starts[0]; pitch < 79 || pitch > 96 {
		t.Fatalf("line tops are %d px apart, want near 89 px", pitch)
	}
}

func TestPostersPlusShareLinkDropsKeysAndExpandsShortNames(t *testing.T) {
	link := "https://pp.example/poster?tmdb_id={tmdb_id?}&imdb_id={imdb_id?}&type={type}&shape={shape}" +
		"&access_key=SECRET-A&tmdb_key=SECRET-B&mdblist_key=SECRET-C&rdm=4&rating_display_mode=2" +
		"&vpcb=0&sm=notch&mw=lb:.8,rt:.2&lf=oswald&share=1"
	got, err := readPostersPlusDesign(strings.NewReader(link))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(got)
	if strings.Contains(string(raw), "SECRET") || strings.Contains(string(raw), "pp.example") {
		t.Fatalf("import leaked a key or the link's host: %s", raw)
	}
	for _, name := range []string{"access_key", "imdb_id", "mdblist_key", "tmdb_id", "tmdb_key", "type"} {
		if !strings.Contains(strings.Join(got.Removed, ","), name) {
			t.Fatalf("removed = %v, missing %s", got.Removed, name)
		}
	}
	// The long spelling wins over the short one, as upstream reads it.
	if got.Design.RatingLayout != RatingLayoutClean || got.Design.RibbonShape != RibbonShapeNotch || got.Design.Vignette != VignetteDark {
		t.Fatalf("design = %+v", got.Design)
	}
	if got.Shape != "portrait" {
		t.Fatalf("shape = %q", got.Shape)
	}
	if !hasPostersPlusRow(got, "Label font: oswald", "ready") || got.Design.Layers == nil || got.Design.Layers.Font != "oswald" {
		t.Fatalf("font not reported: %+v", got.Report)
	}
	if !hasPostersPlusRow(got, "movie_weights", "skipped") {
		t.Fatalf("weights not reported as data: %+v", got.Report)
	}
}

func TestPostersPlusDefaultsAreReported(t *testing.T) {
	got, err := readPostersPlusDesign(strings.NewReader("share=1"))
	if err != nil {
		t.Fatal(err)
	}
	// Upstream defaults: Rating Bar, diagonal sash, dark high bands, Quality Notch, Inter.
	if got.Design.RatingLayout != RatingLayoutScoreBar || got.Design.RibbonShape != RibbonShapeSash ||
		got.Design.Vignette != VignetteDark || got.Design.ArtworkMode != ArtworkModeTextless {
		t.Fatalf("design = %+v", got.Design)
	}
	for _, name := range []string{"Dark top shade (high)", "Dark bottom shade (high)", "Rating bar", "Label font: inter", "Quality notch"} {
		found := false
		for _, row := range got.Report {
			found = found || row.Name == name
		}
		if !found {
			t.Fatalf("default element %q not reported: %+v", name, got.Report)
		}
	}
	// Ready means the fidelity corpus proves the layer; keep this list in
	// step with what scripts/postersplus-fidelity measures.
	exact := map[string]bool{
		"Textless artwork with title logo": true, "Logo size and position": true,
		"Dark top shade (high)": true, "Dark bottom shade (high)": true, "Label font: inter": true,
		"Minimalist line": true, "Rating text colour": true, "Diagonal sash": true, "Clean rating": true, "Rating bar": true, "Quality notch": true,
	}
	for _, row := range got.Report {
		if row.Status == "ready" && !exact[row.Name] {
			t.Fatalf("only proven layers may be ready: %+v", row)
		}
	}
}

func TestPostersPlusLinkForEitherShapeCarriesBoth(t *testing.T) {
	settings := "&rdm=3&_vpcb=0&vpcb=1&bgr=off&_bgr=medium&_ls=1.3&_hr=1&_art=original&_lp=top_right"
	both, err := readPostersPlusDesign(strings.NewReader("https://pp.example/poster?shape={shape}" + settings))
	if err != nil {
		t.Fatal(err)
	}
	look := both.Design.Canvas.LandscapeLook
	if both.Shape != "portrait" || both.Design.RatingLayout != RatingLayoutMinimalist || look == nil {
		t.Fatalf("link holds a poster and a wide card: %+v", both)
	}
	if look.Shade != "black" || look.ShadeReach != .38 || look.LogoScale != 1.3 || look.Artwork != "original" ||
		look.LogoAnchor != "right" || !look.LogoTop || strings.Join(look.Details, ",") != "genre,year" {
		t.Fatalf("wide card = %+v", look)
	}
	if both.Design.Layers.BottomShade != nil {
		t.Fatal("the wide card's shade reached the poster")
	}
	// A link for wide posters alone says nothing of the poster, so that stays.
	alone, err := readPostersPlusDesign(strings.NewReader("shape=landscape" + settings))
	if err != nil {
		t.Fatal(err)
	}
	if d := alone.Design; alone.Shape != "landscape" || d.Canvas.LandscapeLook == nil || d.Layers != nil || d.ArtworkMode != "" || d.RatingLayout != "" {
		t.Fatalf("wide link changed the poster: %+v", d)
	}
}

func TestPostersPlusSaysWhatAWideCardCannotShow(t *testing.T) {
	got, err := readPostersPlusDesign(strings.NewReader("shape=landscape&_bdm=7&_tst=ribbon&_gs=1&_rb=1&landscape_made_up=1"))
	if err != nil {
		t.Fatal(err)
	}
	for name, status := range map[string]string{
		"Wide card: graphic badges": "skipped", "Wide card: trending ribbon": "adjusted", "Wide card: rating logos": "adjusted",
		"Wide card: grey while a film is in cinemas": "skipped", "landscape_made_up": "skipped",
	} {
		if !hasPostersPlusRow(got, name, status) {
			t.Errorf("%q is not reported as %s: %+v", name, status, got.Report)
		}
	}
}

func TestPostersPlusRejectsNonsenseAndHugeLinks(t *testing.T) {
	if _, err := readPostersPlusDesign(strings.NewReader("   ")); err == nil {
		t.Fatal("empty link accepted")
	}
	var b strings.Builder
	for i := range maxPostersPlusParams + 1 {
		fmt.Fprintf(&b, "p%d=1&", i)
	}
	if _, err := readPostersPlusDesign(strings.NewReader(b.String())); err == nil {
		t.Fatal("oversized link accepted")
	}
	got, err := readPostersPlusDesign(strings.NewReader("rdm=3&made_up_setting=1&BAD%20NAME=2"))
	if err != nil {
		t.Fatal(err)
	}
	if !hasPostersPlusRow(got, "made_up_setting", "skipped") {
		t.Fatalf("unknown setting not listed: %+v", got.Report)
	}
}

func TestPostersPlusImportRoute(t *testing.T) {
	r := chi.NewRouter()
	r.Post("/import/{format:ether|kometa|postersplus}", importStudioDesign)
	body := `{"text":"https://pp.example/poster?rdm=3&access_key=SECRET&share=1"}`
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/import/postersplus", strings.NewReader(body)))
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "SECRET") {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	var out postersPlusImport
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Design.RatingLayout != RatingLayoutMinimalist {
		t.Fatalf("decode %v: %+v", err, out)
	}
}

// A black or metal plate shows nothing of the art, so a design may hold one and no
// part that takes a colour from the art. In 0.4.2 such a poster ended the server.
func TestPostersPlusPlatesWithoutArtColourAreDrawn(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	title := &core.Title{Key: core.MovieKey(42), Type: core.TypeMovie, Title: "Arrival", Year: 2026, Genres: []string{"Drama"}, Released: now.Add(-48 * time.Hour), CinemaReleased: now.Add(-48 * time.Hour), PosterPath: "/image.png"}
	poster := makeTestPosterJPEG(t, 500, 750, color.RGBA{90, 60, 40, 255})
	const plain = "vignette_poster_color=false&vignette_poster_color_bottom=false&vignette_poster_color_top=false&sash_poster_color=false"
	for name, link := range map[string]string{
		"gold bar":     "rating_display_mode=4&bar_style=gold&sash_mode=hidden",
		"silver bar":   "rating_display_mode=4&bar_style=silver&sash_mode=hidden",
		"black bar":    "rating_display_mode=4&bar_style=pure_black&sash_mode=hidden",
		"gold notch":   "rating_display_mode=0&sash_mode=notch&sash_badge_style=gold",
		"silver notch": "rating_display_mode=0&sash_mode=notch&sash_badge_style=silver",
		"black notch":  "rating_display_mode=0&sash_mode=notch&sash_badge_style=black",
	} {
		for _, once := range []string{"", "shade"} { // the glass of a plate that was frosted before stays in the design
			got, err := readPostersPlusDesign(strings.NewReader(plain + "&" + link))
			if err != nil {
				t.Fatal(name, err)
			}
			layers := got.Design.Layers
			if layers.usesArtColor() {
				t.Fatalf("%s: the design takes a colour from the art, so this proves nothing", name)
			}
			glass := &Glass{Tone: once, Opacity: .8}
			switch {
			case layers.Notch != nil && once != "":
				layers.Notch.Glass = glass
			case layers.Notch == nil && once != "":
				layers.Info.Plate.Glass = glass
			}
			s := New(store.OpenTest(t), Options{
				Now:    func() time.Time { return now },
				Images: &studioFakeImages{poster: poster},
				Variants: func(context.Context, *core.Title, string) (Artwork, error) {
					return Artwork{Posters: []Variant{{Path: "/textless.jpg"}}}, nil // a printed title gets no plate
				},
			})
			defer s.Close()
			cfg := normalizeSettings(ApplyOverride(Settings{Enabled: true}, got.Design))
			preview := context.WithValue(t.Context(), previewSettingsKey{}, cfg)
			if _, _, err := s.Poster(context.WithValue(preview, canvasPreviewKey{}, &canvasPreview{}), nil, title, "en"); err != nil {
				t.Errorf("%s %s: previewed: %v", name, once, err)
			}
			if err := s.SaveSettings(t.Context(), cfg); err != nil {
				t.Fatal(name, err)
			}
			if out, _, err := s.Poster(t.Context(), nil, title, "en"); err != nil || len(out) == 0 {
				t.Errorf("%s %s: drawn: %v", name, once, err)
			}
		}
	}
}

func hasPostersPlusRow(got postersPlusImport, name, status string) bool {
	for _, row := range got.Report {
		if row.Name == name && row.Status == status {
			return true
		}
	}
	return false
}

// A link's own order of labels, and the kinds it leaves out, are kept as far
// as Ether knows the facts.
func TestPostersPlusLabelOrderBecomesTheFacts(t *testing.T) {
	facts := func(link string) (tall, wide string) {
		t.Helper()
		got, err := readPostersPlusDesign(strings.NewReader("shape={shape}&sm=notch" + link))
		if err != nil {
			t.Fatal(err)
		}
		if !*got.Design.Status {
			tall = "off"
		} else {
			tall = strings.Join(got.Design.Layers.Labels, ",")
		}
		look := got.Design.Canvas.LandscapeLook
		if look.Badge == "off" {
			return tall, "off"
		}
		return tall, strings.Join(look.BadgeLabels, ",")
	}
	const all = "watchlist,wins,gg_wins,festival,pic_noms,metacritic,gg_noms,trending,trending_broad,new_release,just_added,new_season,season_finale,studio,director,cast,blockbuster,cult,foreign,true_story,short_film,mini_series,binge_ready,returning,airing,premiere,cancelled,ended,physical,streaming,cinema,production,renewed"
	const usual = "picture_win,globe_win,nominee,metacritic,trending,trending_broad,recent_film,just_added,season_start,season_finale,studio,known_maker,known_cast,cult,foreign,true_story,short_film,mini_series,binge_ready,returning,airing,premiere,cancelled,ended,physical,streaming,cinema,production,renewed,anime_foreign"
	for link, want := range map[string][2]string{
		"":                                       {usual, usual},
		"&sp=" + all:                             {usual, usual},
		"&sp=wins,director,-trending":            {"picture_win,known_maker", "picture_win,known_maker"},
		"&sp=gg_wins,wins":                       {"globe_win,picture_win", "globe_win,picture_win"},
		"&sp=foreign,ended&afs=false":            {"foreign,ended", "foreign,ended"},
		"&_sp=trending":                          {usual, "trending"},
		"&sp=-wins,-trending&_sp=ended,trending": {"off", "ended,trending"},
	} {
		if tall, wide := facts(link); tall != want[0] || wide != want[1] {
			t.Errorf("%q: poster %q, wide card %q, want %q", link, tall, wide, want)
		}
	}
	if tall, wide := facts("&sp=default,production@25&_sp=default2,production@25"); !strings.Contains(tall, "premiere,production,airing") || !strings.Contains(wide, "airing,production,premiere") {
		t.Errorf("legacy and current priorities use different positions: poster %q, wide %q", tall, wide)
	}
	got, err := readPostersPlusDesign(strings.NewReader("shape={shape}&sp=" + all))
	if err != nil {
		t.Fatal(err)
	}
	if !hasPostersPlusRow(got, "watchlist (Ether watchlists are per person), festival (festival prizes are not stored), blockbuster (box office is not stored)", "skipped") {
		t.Errorf("missing combined skipped sash report: %+v", got.Report)
	}
	const downgrade = "award,nominee,trending,new_release,new_season,maker,new_episode,status"
	if tall, wide := strings.Join(got.Design.Layers.Facts, ","), strings.Join(got.Design.Canvas.LandscapeLook.BadgeFacts, ","); tall != downgrade || wide != downgrade {
		t.Errorf("orders read by older Ether: poster %q, wide %q, both want %q", tall, wide, downgrade)
	}
}
