package overlays

import (
	"context"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/overlays/landscapelook"
)

func TestLogoBadgeInkTracksGlassContrast(t *testing.T) {
	for _, tc := range []struct {
		fill  rgbf
		light bool
	}{
		{rgbf{.89, .28, .28}, true},
		{rgbf{.94, .77, .45}, false},
	} {
		if _, light := logoBadgeTone(tc.fill, tc.fill, .86); light != tc.light {
			t.Errorf("glass fill %v: light ink = %v, want %v", tc.fill, light, tc.light)
		}
	}
}

func TestLogoBadgeWithOffCardCentre(t *testing.T) {
	s := New(nil, Options{})
	dst := image.NewRGBA(image.Rect(0, 0, 48, 32))
	r := image.Rect(-35, 12, 4, 13)
	lt, err := s.labelText(&DesignLayers{Font: "inter"}, 6)
	if err != nil {
		t.Fatal(err)
	}
	look := wideLook{
		set: landscapelook.Settings{BadgeByLogo: true}, logoRect: image.Rect(0, 16, 16, 22),
		badge: "Badge", badgeTxt: lt, badgeRect: r, bare: image.NewRGBA(r.Inset(-1).Intersect(dst.Bounds())),
	}
	look.paintBadge(dst, readArtColors(dst, look.tint()))
}

// Whatever a title is called, and wherever a design puts them, the logo or
// title, the badge and the details line keep clear of each other.
func TestWideCardPartsNeverOverlap(t *testing.T) {
	s := New(nil, Options{})
	art := image.NewRGBA(image.Rect(0, 0, 1000, 563))
	draw.Draw(art, art.Bounds(), image.NewUniform(color.NRGBA{120, 60, 40, 255}), image.Point{}, draw.Src)
	wide := image.NewRGBA(image.Rect(0, 0, 900, 90))
	draw.Draw(wide, wide.Bounds(), image.White, image.Point{}, draw.Src)
	tall := image.NewRGBA(image.Rect(0, 0, 300, 300))
	draw.Draw(tall, tall.Bounds(), image.White, image.Point{}, draw.Src)
	contents := map[string]wideContent{
		"wide logo":  {logo: wide, label: "Emmy Nominee", genre: "Action & Adventure", year: 2022, score: 83},
		"tall logo":  {logo: tall, label: "New Season", genre: "Documentary", year: 2022, score: 100},
		"long title": {title: "The Extraordinary Voyage of the Celestial Wanderer and Her Companions", label: "Leaving December 31", genre: "Wissenschaft & Fantasy", year: 1999, score: 7},
		"one word":   {title: "Donaudampfschifffahrtsgesellschaftskapitän", genre: "Krimi", year: 2020},
	}
	for _, logo := range []string{"", "center", "right", "top-left", "top-center", "top-right"} {
		for _, badge := range []string{"", "top-right", "bottom-left", "bottom-right", "by the logo"} {
			for _, details := range []string{"", "bottom-left", "bottom-center", "bottom-right", "top-left", "top-right"} {
				for name, c := range contents {
					set := landscapelook.Settings{BadgeAnchor: badge, BadgeByLogo: badge == "by the logo", DetailsPos: details, LogoScale: 1.5, DetailsScale: 1.4}
					set.LogoAnchor, set.LogoTop = strings.CutPrefix(logo, "top-")
					l, err := s.planWideLook(art, set, c, nil)
					if err != nil {
						t.Fatal(err)
					}
					at := fmt.Sprintf("%s, logo %q, badge %q, details %q", name, logo, badge, details)
					parts := map[string]image.Rectangle{"logo": l.logoRect, "badge": l.badgeRect, "details": l.partsRect}
					for a, r := range parts {
						if !r.In(art.Bounds()) {
							t.Errorf("%s: %s %v leaves the card", at, a, r)
						}
						for b, q := range parts {
							if a < b && r.Overlaps(q) {
								t.Errorf("%s: %s %v is on %s %v", at, a, r, b, q)
							}
						}
					}
				}
			}
		}
	}
}

// Logos come from outside. One with only a speck that is solid, or only a speck
// in an empty picture, is not blown up from that speck far past the card.
func TestWideCardLogoIsNeverEnlargedPastTheCard(t *testing.T) {
	s := New(nil, Options{})
	card := image.NewRGBA(image.Rect(0, 0, 1920, 1080))
	picture := func(faint, solid image.Rectangle) *image.RGBA {
		img := image.NewRGBA(image.Rect(0, 0, 1280, 500))
		draw.Draw(img, faint, image.NewUniform(color.NRGBA{255, 255, 255, 10}), image.Point{}, draw.Src)
		draw.Draw(img, solid, image.White, image.Point{}, draw.Src)
		return img
	}
	speck := image.Rect(600, 200, 601, 201)
	word := image.Rect(300, 100, 900, 300)
	glow := word.Inset(-40)
	for name, c := range map[string]struct {
		logo *image.RGBA
		want image.Rectangle
	}{
		"a word in its glow":            {picture(glow, word), word},
		"a speck in a faint picture":    {picture(glow, speck), glow},
		"a speck in an empty picture":   {picture(speck, speck), speck},
		"a stripe in a faint picture":   {picture(glow, image.Rect(300, 200, 900, 210)), glow},
		"a glow far wider than the box": {picture(image.Rect(0, 0, 1280, 500), image.Rect(480, 150, 820, 290)), image.Rect(480, 150, 820, 290)},
	} {
		for _, at := range []string{"", "center", "right", "top-left"} {
			l, err := s.planWideLook(card, landscapelook.Settings{LogoAnchor: at, LogoScale: 2}, wideContent{logo: c.logo}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if l.logoFrom != c.want {
				t.Errorf("%s: read as %v, want %v", name, l.logoFrom, c.want)
			}
			// The scaler keeps the enlarged width for every row it reads.
			from, to := l.logoScale()
			if to.Dx()*from.Dy() > 2*card.Bounds().Dx()*c.logo.Bounds().Dy() {
				t.Errorf("%s at %q: %v of the logo is enlarged to %v", name, at, from, to)
			}
			if !l.logoFrom.In(from) || !l.logoRect.In(to) {
				t.Errorf("%s at %q: %v to %v loses a part of the logo", name, at, from, to)
			}
		}
	}
}

func TestPosterGenreIsTheTellingOneInAShortForm(t *testing.T) {
	for want, genres := range map[string][]string{
		"Sci-Fi":  {"Action & Adventure", "Drama", "Sci-Fi & Fantasy"},
		"Action":  {"Drama", "Action & Adventure"},
		"Horror":  {"Comedy", "Horror"},
		"Rom-Com": {"Romance", "Comedy"},
		"Anime":   {"Shounen", "Anime"},
	} {
		if got := posterGenre(genres); got != want {
			t.Errorf("posterGenre(%v) = %q, want %q", genres, got, want)
		}
	}
}

type logoSource struct {
	data  map[string][]byte
	asked []string
}

func (l *logoSource) Get(_ context.Context, path string, _ int) ([]byte, string, error) {
	l.asked = append(l.asked, path)
	if data, ok := l.data[path]; ok {
		return data, "image/png", nil
	}
	return nil, "", core.ErrNotFound
}

// A title that was only ever listed has no logo on record. Its card shows the
// one that came with its artwork, and the source is asked once for both.
func TestClearlogoComesWithTheArtworkWhenNoneIsOnRecord(t *testing.T) {
	images := &logoSource{data: map[string][]byte{"/right.png": makeTestLogoPNG(t, 300, 90)}}
	asked := 0
	s := New(nil, Options{Images: images, Variants: func(context.Context, *core.Title, string) (Artwork, error) {
		asked++
		return Artwork{
			Backdrops: []Variant{{Path: "/plain.png"}},
			Logos:     []Variant{{Path: "/other.png", Language: "ja"}, {Path: "/right.svg", Language: "en"}},
		}, nil
	}})
	cfg := Settings{ArtworkMode: ArtworkModeTextless, Layers: &DesignLayers{Logo: &LogoBox{}}}
	for name, title := range map[string]*core.Title{
		"none on record":    {Type: core.TypeShow, Title: "Andor"},
		"the one on record": {Type: core.TypeShow, Title: "Andor", LogoPath: "/gone.png"},
	} {
		asked = 0
		art := s.resolveArtwork(context.Background(), nil, title, cfg, "en", true, artworkTargetLandscape)
		if len(s.loadClearlogo(context.Background(), title, art.Logos, "en", 1000)) == 0 {
			t.Errorf("%s: no logo, read %s", name, strings.Join(images.asked, ", "))
		}
		if asked != 1 {
			t.Errorf("%s: asked the source %d times", name, asked)
		}
	}
}
