package mediabrowser

import (
	"context"
	"encoding/json"
	"net/http"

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
//
// Skip credits and recap, "Are you still watching?" and spoilers have no
// field these clients read, so they stay Vela's.

// applyAppSettings writes the viewer's app settings into the configuration of
// a user about to be answered. The answer must not go out when it fails: it
// holds the defaults until then, and an app that later saves the whole
// configuration back would store them as the viewer's own choice.
func (i *instance) applyAppSettings(ctx context.Context, v *frontend.Viewer, user map[string]any) error {
	if i.host.AppSettings == nil || v == nil {
		return nil
	}
	reply, err := i.host.AppSettings.AppSettings(ctx, v.ID)
	if err != nil {
		return err
	}
	i.writeAppSettings(user, reply.Settings)
	return nil
}

func (i *instance) writeAppSettings(user map[string]any, settings frontend.AppSettingsDocument) {
	configuration, ok := user["Configuration"].(map[string]any)
	if !ok {
		return
	}
	configuration["EnableNextEpisodeAutoPlay"] = settings.AutoplayNext
	if i.protocol == "emby" {
		configuration["IntroSkipMode"] = embyIntroSkipMode(settings.SkipIntro)
	}
}

// replyOwnUser answers the signed-in viewer's own user.
func (i *instance) replyOwnUser(w http.ResponseWriter, r *http.Request, v *frontend.Viewer, credential string) {
	user := i.userDTOWithTimes(r, v, credential)
	if err := i.applyAppSettings(r.Context(), v, user); err != nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	jsonReply(w, user)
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
	if !patch.hasApp() || i.host.AppSettings == nil || v == nil {
		return nil
	}
	reply, err := i.host.AppSettings.AppSettings(ctx, v.ID)
	if err != nil {
		return err
	}
	current := reply.Settings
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
