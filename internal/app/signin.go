package app

import (
	"context"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/signinwire"
)

func (a *App) wireSignInProviders(local *identity.Local, grants *identity.Grants) {
	identity.ConnectSignInProviders(local, grants, func() []config.SignInProvider {
		return a.cfg.Read().SignInProviders
	}, func() identity.SignInBackend {
		if mgr := a.pluginManager(); mgr != nil {
			return mgr
		}
		return nil
	}, func(ctx context.Context) error {
		if err := a.users.RefreshViewers(ctx); err != nil {
			return err
		}
		if a.safety != nil {
			if err := a.safety.Refresh(ctx); err != nil {
				return err
			}
		}
		if a.catalog != nil {
			if err := a.catalog.RefreshViewerRules(ctx); err != nil {
				return err
			}
		}
		return nil
	})
}

func (a *App) signInPluginChoices(ctx context.Context) ([]admin.SignInChoice, error) {
	out := []admin.SignInChoice{}
	mgr := a.pluginManager()
	if mgr == nil {
		return out, nil
	}
	records, err := mgr.List(ctx)
	if err != nil {
		return nil, err
	}
	for _, record := range records {
		if record.Manifest.HasCapability(plugins.CapSignIn) {
			out = append(out, admin.SignInChoice{ID: record.ID, Name: record.Name, Redirect: record.Manifest.HasCapability(plugins.CapSignInRedirect)})
		}
	}
	return out, nil
}

// redirectSignIn connects the console's redirect sign-in to the sign-in
// plugins the owner configured.
type redirectSignIn struct{ app *App }

func (s redirectSignIn) Providers(ctx context.Context) []frontend.SignOnProvider {
	mgr := s.app.pluginManager()
	if mgr == nil {
		return nil
	}
	var out []frontend.SignOnProvider
	for _, provider := range s.app.cfg.Read().SignInProviders {
		if !mgr.RedirectSignInEnabled(ctx, provider.PluginID) {
			continue
		}
		name := strings.TrimSpace(provider.Label)
		if name == "" {
			if record, err := mgr.Get(ctx, provider.PluginID); err == nil {
				name = record.Name
			}
		}
		out = append(out, frontend.SignOnProvider{ID: provider.PluginID, Name: name, Auto: provider.AutoSignIn})
	}
	return out
}

func (s redirectSignIn) manager() (*plugins.Manager, error) {
	if mgr := s.app.pluginManager(); mgr != nil {
		return mgr, nil
	}
	return nil, plugins.ErrSignInUnavailable
}

func (s redirectSignIn) Start(ctx context.Context, pluginID string, req signinwire.SignInStartRequest) (signinwire.SignInStartResponse, error) {
	mgr, err := s.manager()
	if err != nil {
		return signinwire.SignInStartResponse{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return mgr.StartSignIn(ctx, pluginID, req)
}

func (s redirectSignIn) Complete(ctx context.Context, pluginID string, req signinwire.SignInCompleteRequest) (signinwire.SignInCompleteResponse, error) {
	mgr, err := s.manager()
	if err != nil {
		return signinwire.SignInCompleteResponse{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return mgr.CompleteSignIn(ctx, pluginID, req)
}

func (s redirectSignIn) Logout(ctx context.Context, pluginID string, req signinwire.SignInLogoutRequest) ([]string, error) {
	mgr, err := s.manager()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return mgr.LogoutSignIn(ctx, pluginID, req)
}

// singleSignOn is the redirect provider web players offer: the automatic
// one, or else the first.
func (a *App) singleSignOn(ctx context.Context) (frontend.SignOnProvider, bool) {
	providers := redirectSignIn{app: a}.Providers(ctx)
	for _, p := range providers {
		if p.Auto {
			return p, true
		}
	}
	if len(providers) == 0 {
		return frontend.SignOnProvider{}, false
	}
	return providers[0], true
}
