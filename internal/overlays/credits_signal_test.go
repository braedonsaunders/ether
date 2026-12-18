package overlays

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestCreditsSignalKeywordsAndLocalFallback(t *testing.T) {
	called := 0
	s := &Service{o: Options{Now: func() time.Time { return time.Time{} }, CreditsScene: func(context.Context, *core.User, *core.Title) string {
		called++
		return "mid"
	}}}
	cfg := Settings{Enabled: true, Canvas: &CanvasDesign{CreditsLocal: true, Objects: map[string]ObjectPlacement{"credits": {}}}}
	for _, tc := range []struct {
		keywords []string
		want     string
		calls    int
	}{
		{[]string{"aftercreditsstinger"}, "post", 0},
		{[]string{"duringcreditsstinger"}, "mid", 0},
		{[]string{"aftercreditsstinger", "duringcreditsstinger"}, "both", 0},
		{nil, "mid", 1},
	} {
		title := &core.Title{Type: core.TypeMovie, Keywords: tc.keywords}
		got := s.presentation(context.Background(), nil, title, cfg, "en").Elements.CreditsScene
		if got != tc.want || called != tc.calls {
			t.Fatalf("keywords %v: scene=%q calls=%d", tc.keywords, got, called)
		}
	}

	for _, tc := range []struct {
		name                   string
		enabled, local, hidden bool
		kind                   core.MediaType
	}{
		{"hidden", true, true, true, core.TypeMovie},
		{"disabled", false, true, false, core.TypeMovie},
		{"opted out", true, false, false, core.TypeMovie},
		{"TV", true, true, false, core.TypeShow},
	} {
		called = 0
		cfg.Enabled = tc.enabled
		cfg.Canvas.CreditsLocal = tc.local
		cfg.Canvas.Objects["credits"] = ObjectPlacement{Hidden: tc.hidden}
		got := s.presentation(context.Background(), nil, &core.Title{Type: tc.kind}, cfg, "en").Elements.CreditsScene
		if called != 0 || got != "" {
			t.Errorf("%s: calls=%d scene=%q", tc.name, called, got)
		}
	}
}
