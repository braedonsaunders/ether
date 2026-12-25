package releaseparse

import "testing"

func TestGenericEpisodeTitle(t *testing.T) {
	for title, want := range map[string]bool{
		"Pilot": true, "Pilot (1)": true, "Pilot, Part Two": true, "Chapter One": true, "Chapter 12": true, "Part 1": true, "Part IV": true, "Pt. 3": true, "Episode 7": true, "Folge 2": true,
		"": false, "The Pilot Light": false, "Chapter 5: The Lamplighter": false, "Part of the Family": false, "Seven": false, "101": false, "The Blue Harbour": false,
	} {
		if got := GenericEpisodeTitle(title); got != want {
			t.Errorf("%q: %t", title, got)
		}
	}
}
