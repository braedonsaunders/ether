package resolver

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

// Every title of a page asks for the fingerprint, so unchanged settings are
// encoded once, and a saved change is seen at once.
func TestDetailSettingsSumFollowsTheConfig(t *testing.T) {
	cfg := config.Defaults(t.TempDir())
	s := New(nil, nil, nil, cfg, Options{})
	sum := func() [32]byte {
		t.Helper()
		got, err := s.detailSettingsSum()
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	first := sum()
	if n := testing.AllocsPerRun(100, func() { sum() }); n != 0 {
		t.Errorf("unchanged settings cost %v allocations", n)
	}
	cfg.Quality.Profiles[0].AllowCam = !cfg.Quality.Profiles[0].AllowCam
	s.UpdateConfig(cfg)
	second := sum()
	if second == first {
		t.Error("a changed quality profile keeps the fingerprint")
	}
	cfg.Resolver.HealthSamples++
	s.UpdateConfig(cfg)
	if sum() == second {
		t.Error("a changed resolver setting keeps the fingerprint")
	}
}
