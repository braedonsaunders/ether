package core

import (
	"encoding/json"
	"slices"
	"testing"
)

// The episode title lists are catalogue knowledge and can change between
// preparing a copy and playing it, so they must not decide whether two copies
// are the same file.
func TestSameFileIgnoresEpisodeTitleLists(t *testing.T) {
	prepared := &ReleaseTarget{Season: 1, Episode: 1, EpisodeTitle: "The Engram"}
	played := *prepared
	played.TitleLanguages = []string{"en"}
	played.OtherEpisodeTitles = []string{"Encoding", "Consolidation"}
	if !prepared.SameFile(&played) || !played.SameFile(prepared) {
		t.Error("targets differing only in the episode title lists are not the same file")
	}
	other := played
	other.Episode = 2
	if prepared.SameFile(&other) {
		t.Error("a different episode compared equal")
	}
}

// A resumed play reads its target back from storage and still needs the lists
// to accept the dubbed file.
func TestTargetEpisodeTitleListsSurviveJSONRoundTrip(t *testing.T) {
	want := ReleaseTarget{
		Season: 1, Episode: 1, EpisodeTitle: "The Engram",
		TitleLanguages:     []string{"en"},
		OtherEpisodeTitles: []string{"Encoding", "Consolidation"},
	}
	raw, err := json.Marshal(&want)
	if err != nil {
		t.Fatal(err)
	}
	var got ReleaseTarget
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.TitleLanguages, want.TitleLanguages) {
		t.Errorf("titleLanguages = %v, want %v", got.TitleLanguages, want.TitleLanguages)
	}
	if !slices.Equal(got.OtherEpisodeTitles, want.OtherEpisodeTitles) {
		t.Errorf("otherEpisodeTitles = %v, want %v", got.OtherEpisodeTitles, want.OtherEpisodeTitles)
	}
}
