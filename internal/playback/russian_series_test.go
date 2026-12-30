package playback

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

func TestRussianSeriesPacks(t *testing.T) {
	data, err := os.ReadFile("../releaseparse/testdata/russian_series.txt")
	if err != nil {
		t.Fatal(err)
	}
	m := newHarness(t, nil, nil).m
	for _, name := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		t.Run(name, func(t *testing.T) {
			show, year, season := "Darkwing Duck", 1991, 2
			if strings.Contains(name, "Bluey") {
				show, year, season = "Bluey", 2018, 1
			}
			title := &core.Title{Type: core.TypeEpisode, ShowTitle: show, ShowYear: year, Season: season, Episode: 5, Title: "The Mystery"}
			r := core.Release{ID: "pack", Name: name, Info: releaseparse.Parse(name), Protocol: core.ProtocolTorrent}
			r.Target = &core.ReleaseTarget{ThroughNumbered: len(r.Info.Seasons) > 1, ShowYear: year, Season: season, Episode: 5, EpisodeTitle: title.Title}
			if reason := m.releaseIdentityRejection(t.Context(), r, title); reason != "" {
				t.Errorf("playback refused: %s", reason)
			}
		})
	}
}

func TestRussianPackResume(t *testing.T) {
	title := &core.Title{Type: core.TypeEpisode, Season: 2, Episode: 5, AbsoluteEpisode: 70}
	for file, want := range map[string]bool{
		"Season 2/Show - 05.mkv": true,
		"Show - 05.mkv":          false,
		"S02E05 (070).mkv":       true,
		"S02E05 (071).mkv":       false,
		"05. Начало.mkv":         false,
		"70. Конец.mkv":          true,
		"S02E05.mkv":             true,
		"video.mkv":              false,
	} {
		data := []byte(debridPayloadPrefix + `{"path":"` + file + `","target":{"season":2,"episode":5,"absoluteEpisode":70,"throughNumbered":true}}`)
		if payloadMatchesTitle(data, title) != want {
			t.Errorf("resume %q: want match %t", file, want)
		}
	}
}

func TestRussianPackKeyResume(t *testing.T) {
	h := newHarness(t, nil, nil)
	for i, tc := range []struct {
		path    string
		current bool
		want    bool
	}{
		{"70. Конец.mkv", true, true},
		{"05. Начало.mkv", false, false},
	} {
		key := core.EpisodeKey(int64(321+i), 2, 5)
		h.catalog.titles[key] = &core.Title{Key: key, Type: core.TypeEpisode, ShowTitle: "Darkwing Duck", Season: 2, Episode: 5, AbsoluteEpisode: 70}
		name := "Чёрный Плащ / Darkwing Duck [S01-03] (1991-1992) SATRip | D"
		target := &core.ReleaseTarget{Season: 2, Episode: 5, ThroughNumbered: tc.current}
		if tc.current {
			target.AbsoluteEpisode = 70
		}
		r := core.Release{ID: "pack", Protocol: core.ProtocolTorrent, Name: name, Info: releaseparse.Parse(name), Target: target}
		data, err := json.Marshal(map[string]any{"path": tc.path, "target": target})
		if err != nil {
			t.Fatal(err)
		}
		res := &core.Resolution{Title: key, Release: r, NZB: append([]byte(debridPayloadPrefix), data...)}
		if err := h.m.Remember(t.Context(), owner, key, defaultCaps("c1"), res); err != nil {
			t.Fatal(err)
		}
		if rp, err := h.m.ResumePoint(t.Context(), owner.ID, key); err != nil || (rp != nil) != tc.want {
			t.Errorf("%s: resumed %t, want %t, err %v", tc.path, rp != nil, tc.want, err)
		}
	}
}
