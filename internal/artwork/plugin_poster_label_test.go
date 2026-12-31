package artwork

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestPluginGeneratedPostersUseTheirLevelLabel(t *testing.T) {
	station := &core.Title{
		Key:              core.PluginKey(9101),
		Type:             core.TypeMovie,
		Title:            "Radio One",
		KindLabel:        "Station",
		KindPresentation: &core.KindTitlePresentation{CardShape: core.CardSquare},
	}
	p, ok := ForTitle(station)
	if !ok {
		t.Fatal("expected generated poster for a station without a favicon")
	}
	if p.Kind != "STATION" || p.Request().Subtitle != "STATION" {
		t.Fatalf("station poster kind = %q, request subtitle = %q, want STATION", p.Kind, p.Request().Subtitle)
	}
	if !p.Square || !p.Request().Square {
		t.Fatal("square station presentation must produce a square generated poster")
	}

	country := &core.Title{
		Key:       core.PluginKey(9102),
		Type:      core.TypeShow,
		Title:     "Andorra",
		KindLabel: "Country",
	}
	cp, ok := ForTitle(country)
	if !ok {
		t.Fatal("expected generated poster for a country container")
	}
	if cp.Kind != "COUNTRY" || cp.Request().Subtitle != "COUNTRY" {
		t.Fatalf("country poster kind = %q, request subtitle = %q, want COUNTRY", cp.Kind, cp.Request().Subtitle)
	}

	// Ordinary films and shows keep their structural labels.
	film := &core.Title{Key: core.MovieKey(42), Type: core.TypeMovie, Title: "A Film"}
	if fp, ok := ForTitle(film); !ok || fp.Kind != "" || fp.Request().Subtitle != "FILM" {
		t.Fatalf("film poster = (%+v, %v), want FILM", fp, ok)
	}
	series := &core.Title{Key: core.ShowKey(43), Type: core.TypeShow, Title: "A Series"}
	if sp, ok := ForTitle(series); !ok || sp.Kind != "" || sp.Request().Subtitle != "SERIES" {
		t.Fatalf("series poster = (%+v, %v), want SERIES", sp, ok)
	}
}
