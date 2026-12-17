package config

import (
	"errors"
	"strings"
)

// SignInProvider enables one installed plugin and orders its group mappings.
type SignInProvider struct {
	PluginID string        `json:"pluginId"`
	Create   bool          `json:"createViewers"`
	Groups   []SignInGroup `json:"groups"`
	// Label names a browser redirect provider on its sign-in button
	// ("Sign in with Pocket ID"). Empty uses the plugin's name.
	Label string `json:"label,omitempty"`
	// AutoSignIn sends a person who opens a browser page without a session
	// straight to this redirect provider. Apps, TVs and embedded web views
	// keep the normal sign-in screen, and ?local=1 always shows it.
	AutoSignIn bool `json:"autoSignIn,omitempty"`
}

// SignInGroup copies access settings from a viewer and optionally assigns a
// console role. The first matching mapping wins.
type SignInGroup struct {
	Group    string `json:"group"`
	ViewerID int64  `json:"viewerId"`
	RoleID   int64  `json:"roleId,omitempty"`
}

func ValidateSignInProviders(providers []SignInProvider) error {
	if len(providers) > 16 {
		return errors.New("Too many sign-in providers.")
	}
	seen := map[string]bool{}
	auto := 0
	for _, provider := range providers {
		if provider.PluginID == "" || strings.Contains(provider.PluginID, ":") || seen[provider.PluginID] || len(provider.Groups) > 100 {
			return errors.New("Check the sign-in providers and their groups.")
		}
		if len(provider.Label) > 64 || strings.ContainsAny(provider.Label, "<>\"\r\n") {
			return errors.New("Keep the sign-in button name short and plain.")
		}
		if provider.AutoSignIn {
			if auto++; auto > 1 {
				return errors.New("Only one sign-in provider can sign people in automatically.")
			}
		}
		seen[provider.PluginID] = true
		groups := map[string]bool{}
		for _, group := range provider.Groups {
			key := strings.ToLower(strings.TrimSpace(group.Group))
			if key == "" || groups[key] || group.ViewerID <= 0 || group.RoleID < 0 {
				return errors.New("Enter a unique group and choose whose access settings it uses.")
			}
			groups[key] = true
		}
	}
	return nil
}
