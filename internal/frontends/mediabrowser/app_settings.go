package mediabrowser

import (
	"context"
	"encoding/json"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// The viewer's app settings (package appprefs) are kept on the server for
// Vela. Jellyfin and Emby clients get the ones they read from the user:
//
//   - EnableNextEpisodeAutoPlay (Configuration): Jellyfin Web and the
//     Jellyfin and Emby apps start the next episode on their own when it is
//     on. A client that saves it back changes the viewer's setting.
//   - IntroSkipMode (Emby Configuration): Emby's skip intro control. A
//     client that saves it back changes the viewer's skip intro setting.
//   - RemoteClientBitrateLimit (Policy): the Wi-Fi streaming quality as a
//     bitrate, never above the owner's own cap. PlaybackInfo holds every
//     stream to it, so it applies whichever client the viewer uses.
//
// Skip credits and recap, "Are you still watching?", spoilers, the mobile
// data quality and brain rot mode have no field these clients read, so they
// stay Vela's.

// appSettings is the viewer's app settings, or false when the host has none.
func (i *instance) appSettings(ctx context.Context, v *frontend.Viewer) (frontend.AppSettingsDocument, bool) {
	if i.host.AppSettings == nil || v == nil {
		return frontend.AppSettingsDocument{}, false
	}
	reply, err := i.host.AppSettings.AppSettings(ctx, v.ID)
	if err != nil {
		return frontend.AppSettingsDocument{}, false
	}
	return reply.Settings, true
}

// applyAppSettings writes the viewer's app settings into a user's policy and
// configuration.
func (i *instance) applyAppSettings(ctx context.Context, v *frontend.Viewer, policy, configuration map[string]any) {
	settings, ok := i.appSettings(ctx, v)
	if !ok {
		return
	}
	configuration["EnableNextEpisodeAutoPlay"] = settings.AutoplayNext
	if i.protocol == "emby" {
		configuration["IntroSkipMode"] = embyIntroSkipMode(settings.SkipIntro)
	}
	if limit := frontend.StreamingQualityBitrate(settings.StreamingQualityWifi); limit > 0 {
		if current, _ := policy["RemoteClientBitrateLimit"].(int); current <= 0 || limit < current {
			policy["RemoteClientBitrateLimit"] = limit
		}
	}
}

// appStreamingCap is the most a stream for the viewer may use, in bits per
// second, from their Wi-Fi streaming quality; 0 is no cap.
func (i *instance) appStreamingCap(ctx context.Context, v *frontend.Viewer) int {
	settings, ok := i.appSettings(ctx, v)
	if !ok {
		return 0
	}
	return frontend.StreamingQualityBitrate(settings.StreamingQualityWifi)
}

// embyIntroSkipMode is Emby's IntroSkipMode for a skip mode.
func embyIntroSkipMode(mode string) string {
	switch mode {
	case "automatic":
		return "AutoSkip"
	case "off":
		return "None"
	}
	return "ShowButton"
}

// appSkipMode is the skip mode for Emby's IntroSkipMode, or "" for a value
// Ether does not know.
func appSkipMode(emby string) string {
	switch emby {
	case "ShowButton":
		return "button"
	case "AutoSkip":
		return "automatic"
	case "None":
		return "off"
	}
	return ""
}

// saveAppSettings applies what a client saved in the user's configuration
// to the viewer's app settings. A value equal to the current one is not
// written, so a client echoing the whole configuration back (as Jellyfin Web
// does for any change) never stores settings the viewer did not change.
func (i *instance) saveAppSettings(ctx context.Context, v *frontend.Viewer, patch userConfigurationPatch) error {
	if !patch.hasApp() {
		return nil
	}
	current, ok := i.appSettings(ctx, v)
	if !ok {
		return nil
	}
	change := map[string]any{}
	if patch.nextEpisodeAutoPlay != nil && *patch.nextEpisodeAutoPlay != current.AutoplayNext {
		change["autoplayNext"] = *patch.nextEpisodeAutoPlay
	}
	if patch.skipIntro != "" && patch.skipIntro != current.SkipIntro {
		change["skipIntro"] = patch.skipIntro
	}
	if len(change) == 0 {
		return nil
	}
	raw, err := json.Marshal(change)
	if err != nil {
		return err
	}
	_, err = i.host.AppSettings.SaveAppSettings(ctx, v.ID, raw)
	return err
}
