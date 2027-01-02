package resolver

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestAllowPhone4K(t *testing.T) {
	phone := core.ClientCaps{Protocol: "plex", Product: "Plezy", Platform: "Android", Device: "Pixel 8", MaxHeight: 1080}
	if got := AllowPhone4K(phone); got.MaxHeight != 2160 || !got.HDR10 || got.DolbyVision {
		t.Fatalf("phone not lifted: %d hdr=%t dv=%t", got.MaxHeight, got.HDR10, got.DolbyVision)
	}
	noHDR := phone
	noHDR.ExplicitNoHDR = true
	if got := AllowPhone4K(noHDR); got.MaxHeight != 2160 || got.HDR10 {
		t.Fatalf("an app's HDR refusal must stay: %+v", got)
	}
	limited := phone
	limited.ExplicitMaxHeight = true
	if got := AllowPhone4K(limited); got.MaxHeight != 1080 {
		t.Fatalf("a limit the app or owner set was lifted to %d", got.MaxHeight)
	}
	browser := core.ClientCaps{Protocol: "plex", Product: "Plex Web", Platform: "Chrome", MaxHeight: 1080}
	if got := AllowPhone4K(browser); got.MaxHeight != 1080 {
		t.Fatalf("a browser was lifted to %d", got.MaxHeight)
	}
}
