package app

import (
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/safety"
	"github.com/braedonsaunders/ether/internal/store"
)

type converter struct {
	directOnly
	off bool
}

func (c converter) VideoTranscodingOff() bool { return c.off }

// A refused play names what keeps the video from being converted: the server's switch, the
// viewer's own, a server without a converter, or the app. "Turned off" was said for all of them.
func TestARefusedConversionNamesItsReason(t *testing.T) {
	for _, tc := range []struct {
		name, setting string
		transcoder    core.Transcoder
		caps          core.ClientCaps
		want, code    string
	}{
		{"the switch", "off", converter{}, core.ClientCaps{}, "turned off on this server", "video_conversion_off"},
		{"the viewer's switch", "on", converter{}, core.ClientCaps{NoVideoTranscode: true}, "turned off for Kid", "video_conversion_off"},
		{"ffmpeg isn't there", "on", nil, core.ClientCaps{}, "no working converter", "video_conversion_off"},
		{"no encoder works", "on", converter{off: true}, core.ClientCaps{}, "no working converter", "video_conversion_off"},
		{"the app", "on", converter{}, core.ClientCaps{NoVideoTranscode: true}, "app asked to play without converting", "client_conversion_refused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := config.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := cfg.Update(func(c *config.Config) error { c.Transcode.VideoTranscoding = tc.setting; return nil }); err != nil {
				t.Fatal(err)
			}
			a := &App{cfg: cfg, log: quietLog(), brokerTranscoder: tc.transcoder}
			viewer := &core.User{ID: 1, Username: "Kid"}
			if a.safety, err = safety.New(t.Context(), store.OpenTest(t)); err != nil {
				t.Fatal(err)
			}
			if tc.name == "the viewer's switch" {
				if err := a.safety.Put(t.Context(), viewer.ID, safety.Policy{VideoTranscodingDisabled: true}); err != nil {
					t.Fatal(err)
				}
			}
			a.initEventBus()
			defer a.eventBus.Close()
			sub := a.eventBus.Subscribe(events.SubscriptionOptions{Name: "test", Patterns: []string{events.EventPlaybackSessionFailed}})
			a.eventBus.PublishPlaybackAttemptFailure(t.Context(), "admission", viewer, core.MovieKey(1), nil, tc.caps, core.ErrVideoTranscodingDisabled, "", time.Time{})
			body := string((<-sub.C()).Payload)
			if !strings.Contains(body, tc.want) || !strings.Contains(body, `"`+tc.code+`"`) {
				t.Errorf("want %q (%s) in %s", tc.want, tc.code, body)
			}
		})
	}
}
