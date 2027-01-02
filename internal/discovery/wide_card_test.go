package discovery

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/overlays"
	"github.com/braedonsaunders/ether/internal/store"
)

// A design for wide cards versions the card alone. A film's page keeps the
// address of its own background, where a picture the owner put in is served.
func TestWideCardDesignLeavesTheBackdropAlone(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	own := ""
	d := &Features{Overlays: overlays.New(db, overlays.Options{
		OwnerArtworkVersion: func(_ context.Context, _ *core.Title, kind string) string {
			if kind == "backdrop" {
				return own
			}
			return ""
		},
	})}
	film := &core.Title{Key: core.MovieKey(7), Type: core.TypeMovie, Title: "Fjord", PosterPath: "/p.jpg", BackdropPath: "/b.jpg"}
	selected := func() ArtworkSelection { return d.SelectArtwork(ctx, &core.User{ID: 1}, film, "en") }
	apply := func(preset string) {
		t.Helper()
		design, ok := overlays.ApplyPreset(overlays.Settings{Enabled: true}, preset)
		if !ok {
			t.Fatalf("no preset %q", preset)
		}
		if err := d.Overlays.SaveSettings(ctx, design); err != nil {
			t.Fatal(err)
		}
	}

	apply("dark_matte")
	if v := selected().WideCardVersion; v != "" {
		t.Fatalf("a design without a wide card has version %q", v)
	}
	seen := map[string]string{}
	check := func(what string) {
		t.Helper()
		got := selected()
		if got.BackdropVersion != "" {
			t.Fatalf("%s: the film's own background moved to version %q", what, got.BackdropVersion)
		}
		if before, ok := seen[got.WideCardVersion]; ok || got.WideCardVersion == "" {
			t.Fatalf("%s: card version %q, as with %q", what, got.WideCardVersion, before)
		}
		seen[got.WideCardVersion] = what
	}
	apply("marquee")
	check("a design")
	own = "owner-1"
	check("the owner's own backdrop")
	own = "owner-2"
	check("another one")
	apply("marquee_tint")
	check("another design")
}
