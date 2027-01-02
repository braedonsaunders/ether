package plex

import (
	"context"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestThirdPartyFirstDetail(t *testing.T) {
	for _, product := range []string{"Plyn", "Other Player"} {
		t.Run(product, func(t *testing.T) {
			f := newFixture()
			defer f.srv.Close()
			p := &shieldMetadataPlayback{Playback: f.playback, facts: core.MediaInfo{Container: "mkv", Streams: []core.StreamInfo{
				{Type: "video", Codec: "hevc", Width: 3840, Height: 2160, DolbyVision: true, DolbyVisionProfile: 8},
				{Type: "audio", Codec: "aac", Index: 1, Language: "en"},
				{Type: "subtitle", Codec: "subrip", Index: 2, Language: "en"},
			}}}
			f.srv.setPlayback(p)
			for range 2 {
				w := f.get(t, "/library/metadata/"+fightClub.Key.String(), "X-Plex-Product", product, "X-Plex-Platform", "webOS")
				body := w.Body.String()
				if w.Code != 200 || p.probes != 1 || !strings.Contains(body, `videoCodec="hevc"`) || !strings.Contains(body, `DOVIProfile="8"`) || len(subtitleTags(body)) != 1 {
					t.Fatalf("first detail: %d probes=%d subtitles=%v", w.Code, p.probes, subtitleTags(body))
				}
			}
		})
	}
}

type slowDetailProbe struct {
	*shieldMetadataPlayback
	bounded bool
}

func (p *slowDetailProbe) ProbeMetadata(ctx context.Context, _ *core.User, _ core.RatingKey, _ core.ClientCaps) error {
	p.probes++
	_, p.bounded = ctx.Deadline()
	return context.DeadlineExceeded
}

func TestThirdPartySlowDetail(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	p := &slowDetailProbe{shieldMetadataPlayback: &shieldMetadataPlayback{Playback: f.playback, facts: sampleInfo}}
	f.srv.setPlayback(p)
	path := "/library/metadata/" + fightClub.Key.String()
	for _, target := range []string{path + "," + alien.Key.String(), "/hubs/promoted?count=12"} {
		if w := f.get(t, target, "X-Plex-Product", "Plyn"); w.Code != 200 || p.probes != 0 {
			t.Fatalf("%s: status=%d probes=%d", target, w.Code, p.probes)
		}
	}
	w := f.get(t, path, "X-Plex-Product", "Plyn")
	if w.Code != 200 || !p.bounded || p.probes != 1 || len(subtitleTags(w.Body.String())) != 0 {
		t.Fatalf("slow first read: status=%d bounded=%t probes=%d", w.Code, p.bounded, p.probes)
	}
	p.ready = true // the outstanding probe has supplied its facts
	w = f.get(t, path, "X-Plex-Product", "Plyn")
	if w.Code != 200 || p.probes != 1 || len(subtitleTags(w.Body.String())) == 0 {
		t.Fatalf("next opening: status=%d probes=%d", w.Code, p.probes)
	}
}
