package resolver

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func candIDs(cands []candidate) []string {
	out := make([]string, len(cands))
	for i, c := range cands {
		out[i] = c.rel.ID
	}
	return out
}

// A viewer's own 480p preference leads with a copy at or below 480p, even
// though it is SD, so an SD copy plays directly instead of a converted HD one.
func TestViewerPreferredQualityFavorsCopyAtOrBelow(t *testing.T) {
	cands := []candidate{
		fallbackTestCand("hd", 1080, false, 0),
		fallbackTestCand("sd", 480, false, 0),
		fallbackTestCand("low", 360, false, 0),
	}
	caps := core.ClientCaps{PreferredSourceHeight: 480, ViewerPreferredHeight: true}
	favorRequestedSource(cands, caps)
	prioritizeOwnerTracksAt(cands, declaredHeight(caps))
	if cands[0].rel.ID != "sd" || cands[2].rel.ID != "hd" {
		t.Fatalf("order = %v, want sd first and hd last", candIDs(cands))
	}
}

// Nothing at or below the preference: normal ranking applies.
func TestViewerPreferredQualityKeepsRankingWhenNothingFits(t *testing.T) {
	cands := []candidate{
		fallbackTestCand("a1080", 1080, false, 0),
		fallbackTestCand("b720", 720, false, 0),
	}
	caps := core.ClientCaps{PreferredSourceHeight: 360, ViewerPreferredHeight: true}
	favorRequestedSource(cands, caps)
	prioritizeOwnerTracksAt(cands, declaredHeight(caps))
	if cands[0].rel.ID != "a1080" || cands[1].rel.ID != "b720" {
		t.Fatalf("order = %v, want a1080 b720", candIDs(cands))
	}
}

// A client's own SD height (not the viewer's setting) keeps the old HD-only
// behavior: no promotion.
func TestClientSDPreferredHeightUnchanged(t *testing.T) {
	cands := []candidate{
		fallbackTestCand("hd", 1080, false, 0),
		fallbackTestCand("sd", 480, false, 0),
	}
	favorRequestedSource(cands, core.ClientCaps{PreferredSourceHeight: 480, ExplicitMaxHeight: true})
	if cands[0].rel.ID != "hd" {
		t.Fatalf("order = %v, want hd first", candIDs(cands))
	}
}

// The viewer's preference outranks a stronger owner track match on a taller
// copy, like a declared client height does.
func TestViewerPreferredQualityBeatsTrackPreferenceAbove(t *testing.T) {
	cands := []candidate{
		fallbackTestCand("hd", 1080, false, 3),
		fallbackTestCand("sd", 480, false, 0),
	}
	caps := core.ClientCaps{PreferredSourceHeight: 480, ViewerPreferredHeight: true}
	favorRequestedSource(cands, caps)
	prioritizeOwnerTracksAt(cands, declaredHeight(caps))
	if cands[0].rel.ID != "sd" {
		t.Fatalf("order = %v, want sd first", candIDs(cands))
	}
}

func TestDeclaredHeight(t *testing.T) {
	for _, tc := range []struct {
		caps core.ClientCaps
		want int
	}{
		{core.ClientCaps{PreferredSourceHeight: 480, ViewerPreferredHeight: true}, 480},
		{core.ClientCaps{PreferredSourceHeight: 1080, ViewerPreferredHeight: true}, 1080},
		{core.ClientCaps{PreferredSourceHeight: 480, ExplicitMaxHeight: true}, 0},
		{core.ClientCaps{PreferredSourceHeight: 1080, ExplicitMaxHeight: true}, 1080},
		{core.ClientCaps{PreferredSourceHeight: 1080}, 0},
		{core.ClientCaps{ViewerPreferredHeight: true}, 0},
	} {
		if got := declaredHeight(tc.caps); got != tc.want {
			t.Errorf("declaredHeight(%+v) = %d, want %d", tc.caps, got, tc.want)
		}
	}
}
