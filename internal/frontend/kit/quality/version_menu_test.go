package quality

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestCompactVersionMenuLabelsDifferentialFactsAndBudget(t *testing.T) {
	rows := []VersionMenuRow{
		{
			Variant: core.ReleaseVariant{
				ID: core.KindAutoVersionID, Auto: true, Availability: core.VersionCached,
				Release: core.Release{ID: "r1", Name: "Show.S01E01.1080p.WEB-DL.AAC2.0.H.265.mkv", Size: 322_122_547, Info: core.ReleaseInfo{Height: 1080, Source: core.SourceWEBDL, AudioCodec: "aac", Channels: "2.0"}},
			},
			ResolutionSuffix: "1080",
		},
		{
			Variant: core.ReleaseVariant{
				ID: core.VersionSelectorPrefix + "tier-2160", Availability: core.VersionFetch,
				Release: core.Release{ID: core.VersionSelectorPrefix + "tier-2160", Info: core.ReleaseInfo{Height: 2160}},
			},
			ResolutionSuffix: "4k",
		},
		{
			Variant: core.ReleaseVariant{
				ID: "r2", Availability: core.VersionFetch,
				Release:     core.Release{ID: "r2", Name: "Show.S01E01.1080p.BluRay.TrueHD.7.1.Atmos.H.264.mkv", Size: 4 << 30, Info: core.ReleaseInfo{Height: 1080, Source: core.SourceBluRay, AudioCodec: "truehd", Channels: "7.1", Atmos: true}},
				MenuEdition: "Director's Commentary Extended Cut",
			},
			ResolutionSuffix: "1080",
		},
		{
			Variant: core.ReleaseVariant{
				ID: "r3", Availability: core.VersionUnavailable,
				Release: core.Release{ID: "r3", Name: "Show.S01E01.720p.WEB-DL.AAC2.0.H.264.mkv", Size: 429_496_730, Info: core.ReleaseInfo{Height: 720, Source: core.SourceWEBDL, AudioCodec: "aac", Channels: "2.0"}},
			},
			ResolutionSuffix: "720",
		},
		{
			Variant: core.ReleaseVariant{
				ID: "r4", Availability: core.VersionFetch,
				Release: core.Release{ID: "r4", Name: "Show.S01E01.480p.DVD.AC3.mkv", Size: 200 << 20, Info: core.ReleaseInfo{Height: 480}},
			},
			ResolutionSuffix: "",
		},
	}

	labels := CompactVersionMenuLabels(rows, "en")
	if labels[0] != "Auto · WEB · Ready" {
		t.Fatalf("labels[0] = %q, want %q", labels[0], "Auto · WEB · Ready")
	}
	if labels[1] != "" {
		t.Fatalf("labels[1] = %q, want empty title so native picker renders '4K' cleanly", labels[1])
	}
	if !strings.Contains(labels[2], "Director's Commentary") || strings.Contains(labels[2], "Alt") || strings.Contains(labels[2], "Needs download") {
		t.Fatalf("labels[2] = %q", labels[2])
	}
	if labels[3] != "Unavailable" {
		t.Fatalf("labels[3] = %q, want %q", labels[3], "Unavailable")
	}
	if labels[4] != "SD" {
		t.Fatalf("labels[4] = %q, want %q", labels[4], "SD")
	}

	// Non-edition rows stay within the 28-rune phone budget before the client suffix.
	for _, idx := range []int{0, 1, 3, 4} {
		if utf8.RuneCountInString(labels[idx]) > 28 {
			t.Fatalf("labels[%d] = %q (%d runes) exceeds 28-rune budget", idx, labels[idx], utf8.RuneCountInString(labels[idx]))
		}
	}
	if TypicalVersionBitrateKbps(rows[1].Variant, "4k") <= 0 || TypicalVersionBitrateKbps(rows[4].Variant, "sd") <= 0 {
		t.Fatal("TypicalVersionBitrateKbps must always return a positive rate")
	}
}
