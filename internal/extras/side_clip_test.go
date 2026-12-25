package extras

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

func TestSideClipConfigRunsWithItsOwnCacheWhetherOrNotTrailersAreOn(t *testing.T) {
	got := SideClipConfig(config.Extras{Enabled: false, TrailerCacheMaxBytes: 1 << 30, ResolverCommand: "yt-dlp"})
	if !got.Enabled || got.TrailerCacheMaxBytes != SideClipCacheMaxBytes || got.ResolverCommand != "yt-dlp" {
		t.Fatalf("SideClipConfig = %+v", got)
	}
}

func TestSideClipRefusesAnythingButAYouTubeID(t *testing.T) {
	s := New(Options{})
	defer s.Close()
	for _, id := range []string{"", "short", "../../etc/passwd", "i0M4ARe9v0Y?x=1", "https://youtu.be/i0M4ARe9v0Y"} {
		if _, err := s.SideClip(context.Background(), id, 0); !errors.Is(err, ErrSideClipInvalid) {
			t.Fatalf("SideClip(%q) error = %v, want ErrSideClipInvalid", id, err)
		}
	}
}

func TestSideClipRefusesAQualityOutsideTheChoices(t *testing.T) {
	s := New(Options{Config: func() config.Extras { return SideClipConfig(config.Extras{}) }})
	for _, height := range []int{-1, 1, 200, 4320} {
		if _, err := s.SideClip(context.Background(), "i0M4ARe9v0Y", height); !errors.Is(err, ErrSideClipInvalid) {
			t.Fatalf("SideClip(height %d) error = %v, want ErrSideClipInvalid", height, err)
		}
	}
}

func TestSideClipQualityGetsItsOwnCacheFile(t *testing.T) {
	s := New(Options{Config: func() config.Extras { return SideClipConfig(config.Extras{}) }})
	base := Extra{Site: "YouTube", SiteKey: "i0M4ARe9v0Y", Source: SourceCommand}
	capped := base
	capped.maxHeight = 480
	if s.trailerGeneration(base) == s.trailerGeneration(capped) {
		t.Fatal("a 480p side clip shares the default clip's cache file")
	}
}

func TestExtraHeightsRoundDownFromTheCap(t *testing.T) {
	for height, want := range map[int][]int{0: {1080, 720, 480, 360}, 480: {480, 360}, 240: {240}, 720: {720, 480, 360}, 2160: {2160, 1080, 720, 480, 360}} {
		if got := extraHeights(height); !slices.Equal(got, want) {
			t.Fatalf("extraHeights(%d) = %v, want %v", height, got, want)
		}
	}
}

func TestSideClipKeepsOnlyTheFirstMinutes(t *testing.T) {
	s := New(Options{Config: func() config.Extras { return SideClipConfig(config.Extras{}) }})
	whole := Extra{Site: "YouTube", SiteKey: "i0M4ARe9v0Y", Source: SourceCommand}
	clip := whole
	clip.maxSeconds = SideClipMaxSeconds
	if s.trailerGeneration(whole) == s.trailerGeneration(clip) {
		t.Fatal("a shortened clip must not share the full video's cache file")
	}
}

func TestYouTubeClientArgKeepsOnlyPlainClientNames(t *testing.T) {
	if got := youTubeClientArg(nil); got != "" {
		t.Fatalf("no clients = %q, want yt-dlp's own choice", got)
	}
	if got := youTubeClientArg([]string{" tv_simply", "web_embedded", "mweb;po_token=x", "", "TV"}); got != "youtube:player_client=tv_simply,web_embedded" {
		t.Fatalf("youTubeClientArg = %q", got)
	}
}

func TestSideClipWithoutACacheIsUnavailable(t *testing.T) {
	s := New(Options{Config: func() config.Extras { return SideClipConfig(config.Extras{}) }})
	defer s.Close()
	if _, err := s.SideClip(context.Background(), "i0M4ARe9v0Y", 0); !errors.Is(err, ErrCacheDisabled) {
		t.Fatalf("SideClip without a cache dir error = %v, want ErrCacheDisabled", err)
	}
}
