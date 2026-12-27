package app

import (
	"context"
	"errors"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv"
)

// A viewer's own IPTV source on /ether/me (admin.MyLiveTVSource). The owner
// turns it on for everyone with liveTV.viewerSources; a viewer then adds one
// M3U playlist whose channels only they see. Kids accounts, the owner and
// viewers with Live TV switched off cannot add one. Imports run on the Live
// TV worker, like the owner's.

// myLiveTVSourcePortal implements admin.MyLiveTVSource.
type myLiveTVSourcePortal struct{ a *App }

type myLiveTVSourceReply struct {
	// Available is true when this viewer may add or change a source now.
	Available   bool                     `json:"available"`
	MaxChannels int                      `json:"maxChannels"`
	Source      *livetv.ViewerSourceView `json:"source"`
}

// allowed reports whether the viewer may have their own source now.
func (m myLiveTVSourcePortal) allowed(ctx context.Context, viewerID int64) (bool, error) {
	a := m.a
	if a.livetv == nil || !a.livetv.Enabled() || !a.cfg.Get().LiveTV.ViewerSources {
		return false, nil
	}
	u, _, status, err := a.kidsStatusOf(ctx, viewerID)
	if err != nil {
		return false, err
	}
	if u.IsOwner || status.State == kidsStateKids {
		return false, nil
	}
	pol, err := a.livetv.Policy(ctx, viewerID)
	if err != nil {
		return false, err
	}
	return !pol.Disabled, nil
}

// kidViewer reports whether the viewer is a Kids account now. Live TV asks
// before it loads or shows a viewer's own source.
func (a *App) kidViewer(viewerID int64) bool {
	return a.safety != nil && a.safety.Get(viewerID).KidProfile
}

// viewerExists reports whether the viewer still has an active account.
func (a *App) viewerExists(ctx context.Context, viewerID int64) (bool, error) {
	if a.users == nil {
		return true, nil
	}
	u, err := a.users.ActiveUser(ctx, viewerID)
	if errors.Is(err, core.ErrUnauthorized) || errors.Is(err, core.ErrNotFound) {
		return false, nil
	}
	return u != nil, err
}

func (m myLiveTVSourcePortal) reply(ctx context.Context, viewerID int64, src *livetv.ViewerSourceView) (myLiveTVSourceReply, error) {
	ok, err := m.allowed(ctx, viewerID)
	if err != nil {
		return myLiveTVSourceReply{}, err
	}
	return myLiveTVSourceReply{Available: ok, MaxChannels: livetv.MaxViewerSourceChannels, Source: src}, nil
}

func (m myLiveTVSourcePortal) LiveTVSource(ctx context.Context, viewerID int64) (any, error) {
	var src *livetv.ViewerSourceView
	if m.a.livetv != nil {
		v, err := m.a.livetv.ViewerSource(ctx, viewerID)
		switch {
		case err == nil:
			src = &v
		case !errors.Is(err, core.ErrNotFound):
			return nil, err
		}
	}
	return m.reply(ctx, viewerID, src)
}

func (m myLiveTVSourcePortal) SaveLiveTVSource(ctx context.Context, viewerID int64, in admin.MyLiveTVSourceInput) (any, error) {
	ok, err := m.allowed(ctx, viewerID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, admin.MyLiveTVSourceInvalid("You can't add your own Live TV source.")
	}
	input := livetv.ViewerSourceInput{
		Name: in.Name, PlaylistURL: in.PlaylistURL, GuideURL: in.GuideURL,
		Username: in.Username, Password: in.Password,
	}
	var v livetv.ViewerSourceView
	if m.a.liveTVRemote() {
		v, err = callLiveTVWorker[livetv.ViewerSourceView](ctx, m.a, "viewer-source-save", liveTVWorkRequest{ViewerID: viewerID, ViewerSource: &input})
	} else {
		v, err = m.a.livetv.SaveViewerSource(ctx, viewerID, input)
	}
	if err != nil {
		return nil, myLiveTVSourceError(err)
	}
	return m.reply(ctx, viewerID, &v)
}

func (m myLiveTVSourcePortal) RefreshLiveTVSource(ctx context.Context, viewerID int64) (any, error) {
	ok, err := m.allowed(ctx, viewerID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, admin.MyLiveTVSourceInvalid("You can't add your own Live TV source.")
	}
	var v livetv.ViewerSourceView
	if m.a.liveTVRemote() {
		v, err = callLiveTVWorker[livetv.ViewerSourceView](ctx, m.a, "viewer-source-refresh", liveTVWorkRequest{ViewerID: viewerID})
	} else {
		v, err = m.a.livetv.RefreshViewerSource(ctx, viewerID)
	}
	if err != nil {
		return nil, myLiveTVSourceError(err)
	}
	return m.reply(ctx, viewerID, &v)
}

// DeleteLiveTVSource works even when the viewer may no longer add one, so
// nobody is left with a source they cannot remove.
func (m myLiveTVSourcePortal) DeleteLiveTVSource(ctx context.Context, viewerID int64) (any, error) {
	if m.a.livetv == nil {
		return nil, core.ErrNotFound
	}
	var err error
	if m.a.liveTVRemote() {
		_, err = callLiveTVWorker[any](ctx, m.a, "viewer-source-delete", liveTVWorkRequest{ViewerID: viewerID})
	} else {
		err = m.a.livetv.DeleteViewerSource(ctx, viewerID)
	}
	if err != nil {
		return nil, myLiveTVSourceError(err)
	}
	return m.reply(ctx, viewerID, nil)
}

func myLiveTVSourceError(err error) error {
	var invalid livetv.ViewerSourceError
	if errors.As(err, &invalid) {
		return admin.MyLiveTVSourceInvalid(string(invalid))
	}
	return err
}
