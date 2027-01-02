package resolver

import (
	"fmt"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// requiredAudioCandidates is every mix of what a ranking can know about a copy
// while a language is required.
func requiredAudioCandidates() []candidate {
	var out []candidate
	for bits := range 1 << 6 {
		flag := func(n int) bool { return bits&(1<<n) != 0 }
		c := candidate{audioRequired: true, audioUnverified: flag(0), audioKnownWrong: flag(1), fallback: flag(2), belowScore: flag(3),
			langOK: true, audioEvidence: core.AudioUnknown}
		if flag(4) {
			c.trackPreference = 1
		}
		if flag(5) {
			c.audioEvidence = core.AudioProbeMismatch
		}
		c.rel = core.Release{ID: fmt.Sprintf("c%02d", bits)}
		out = append(out, c)
	}
	return out
}

// Known to lack the language is last; then what the profile's quality takes;
// audio that is only unconfirmed does not wait behind a poorer copy.
func TestRequiredAudioOrder(t *testing.T) {
	cands := requiredAudioCandidates()
	for _, a := range cands {
		for _, b := range cands {
			want := 0
			for _, pair := range [][2]bool{{a.lacksAudio(), b.lacksAudio()}, {a.belowScore, b.belowScore}, {a.fallback, b.fallback}, {a.audioUnverified, b.audioUnverified}} {
				if pair[0] != pair[1] {
					want = -1
					if pair[0] {
						want = 1
					}
					break
				}
			}
			if want < 0 && (!compareCandidates(a, b) || compareCandidates(b, a)) {
				t.Fatalf("%+v does not lead %+v", a, b)
			}
			if !compareCandidates(a, b) {
				continue
			}
			for _, c := range cands {
				if compareCandidates(b, c) && !compareCandidates(a, c) {
					t.Fatalf("not transitive: %+v, %+v, %+v", a, b, c)
				}
				if !compareCandidates(a, c) && !compareCandidates(c, b) {
					t.Fatalf("ties are not transitive: %+v, %+v, %+v", a, b, c)
				}
			}
		}
	}
}

// Every later sort of a ranked list keeps that order.
func TestRequiredAudioOrderSurvivesLaterSorts(t *testing.T) {
	s := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{})
	t.Cleanup(func() { _ = s.Close() })
	cands := requiredAudioCandidates()
	slices.Reverse(cands)
	for name, order := range map[string]func([]candidate) []candidate{
		"orderCandidates": func(c []candidate) []candidate { return s.orderCandidates(c, &core.Title{}, nil) },
		"ownerTracks": func(c []candidate) []candidate {
			slices.SortStableFunc(c, func(a, b candidate) int { return compareRequiredAudio(a, b) })
			prioritizeOwnerTracksAt(c, 1080)
			return c
		},
	} {
		got := order(slices.Clone(cands))
		if !slices.IsSortedFunc(got, compareRequiredAudio) {
			for _, c := range got {
				t.Logf("%s: lacks %v score %v fallback %v unverified %v", name, c.lacksAudio(), c.belowScore, c.fallback, c.audioUnverified)
			}
			t.Errorf("%s breaks the order", name)
		}
	}
}

// A client that asks for a size or has a slow line still does not take the
// copy below the profile's quality past allowed ones yet to be checked.
func TestRequestedSourceDoesNotPassUncheckedCopy(t *testing.T) {
	large := candidate{audioRequired: true, audioUnverified: true, bandwidth: 1, rel: core.Release{ID: "large", Info: core.ReleaseInfo{Height: 1080}}}
	huge := candidate{audioRequired: true, audioUnverified: true, bandwidth: -1, rel: core.Release{ID: "huge", Info: core.ReleaseInfo{Height: 2160}}}
	small := candidate{audioRequired: true, langOK: true, fallback: true, bandwidth: 1, rel: core.Release{ID: "small", Info: core.ReleaseInfo{Height: 720}}}
	for name, caps := range map[string]core.ClientCaps{
		"size":           {PreferredSourceHeight: 1080},
		"bandwidth":      {MaxBitrateKbps: 20000},
		"slow bandwidth": {MaxBitrateKbps: 8000},
	} {
		cands := []candidate{huge, large, small}
		if name == "slow bandwidth" {
			cands[1].bandwidth, cands[2].bandwidth = -1, -1
		}
		favorRequestedSource(cands, caps)
		if at := slices.IndexFunc(cands, func(c candidate) bool { return c.rel.ID == "small" }); at != 2 {
			t.Errorf("%s: the copy below the profile's quality moved to place %d", name, at+1)
		}
	}
}

// A copy that Auto passes over because of an earlier failure says so.
func TestReusedPickSaysWhyABetterCopyWasPassedOver(t *testing.T) {
	s := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{})
	t.Cleanup(func() { _ = s.Close() })
	better := candidate{rel: core.Release{ID: "better"}, trace: 0, keys: rankKeys{position: 1}}
	pick := candidate{rel: core.Release{ID: "pick"}, trace: 1}
	key := core.MovieKey(1)
	s.noteFailedHealth(better.rel.ID)
	trace := Trace{Candidates: []CandidateTrace{{ReleaseID: "better"}, {ReleaseID: "pick"}}}
	if !s.canReuseAutoWinner(key, []candidate{better, pick}, 1, &trace) {
		t.Fatal("the pick is not reused")
	}
	if got := trace.Candidates[0].Reason; got != "not tried: it failed a moment ago" {
		t.Fatalf("the copy passed over reads %q", got)
	}
}
