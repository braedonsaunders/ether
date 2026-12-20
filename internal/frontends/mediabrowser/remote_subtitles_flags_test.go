package mediabrowser

import (
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// Jellyfin's search result reports the provider's two translation flags.
func TestRemoteSubtitleDTOTranslationFlags(t *testing.T) {
	i := &instance{protocol: "jellyfin"}
	for _, tc := range []struct {
		offer       frontend.SubtitleOffer
		ai, machine bool
	}{
		{frontend.SubtitleOffer{ID: "1", Language: "pl"}, false, false},
		{frontend.SubtitleOffer{ID: "2", Language: "pl", AITranslated: true}, true, false},
		{frontend.SubtitleOffer{ID: "3", Language: "pl", MachineTranslated: true}, false, true},
	} {
		dto := i.remoteSubtitleDTO("pl", "pl", tc.offer)
		if dto["AiTranslated"] != tc.ai || dto["MachineTranslated"] != tc.machine {
			t.Fatalf("offer %s: AiTranslated %v MachineTranslated %v", tc.offer.ID, dto["AiTranslated"], dto["MachineTranslated"])
		}
	}
}

// Emby's search result has no translation flag, so the name carries it.
func TestRemoteSubtitleDTOEmbyNamesMachineTranslation(t *testing.T) {
	i := &instance{protocol: "emby"}
	for _, tc := range []struct {
		offer frontend.SubtitleOffer
		name  string
	}{
		{frontend.SubtitleOffer{ID: "1", Language: "pl", Name: "Movie.2024.1080p"}, "Movie.2024.1080p"},
		{frontend.SubtitleOffer{ID: "2", Language: "pl", Name: "Movie.2024.1080p", AITranslated: true}, "Movie.2024.1080p (machine translated)"},
		{frontend.SubtitleOffer{ID: "3", Language: "pl", Name: "Movie.2024.1080p", MachineTranslated: true}, "Movie.2024.1080p (machine translated)"},
	} {
		if got := i.remoteSubtitleDTO("pl", "pl", tc.offer)["Name"]; got != tc.name {
			t.Fatalf("offer %s: Name %q, want %q", tc.offer.ID, got, tc.name)
		}
	}
}

// A saved machine-translated pick reopens with its label: Jellyfin and Emby
// put the track title, which names it, first in DisplayTitle.
func TestSavedMachineTranslationDisplayTitle(t *testing.T) {
	st := frontend.StreamInfo{Type: "subtitle", Codec: "srt", Language: "pl", External: true,
		Title: "PL (SubDL: Movie.2024.1080p) (machine translated)", MachineTranslated: true}
	if got := mediaStreamDisplayTitle(st); !strings.HasPrefix(got, st.Title) {
		t.Fatalf("DisplayTitle %q does not start with the saved title", got)
	}
}
