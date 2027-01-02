package app

import (
	"context"
	"encoding/json"

	"github.com/braedonsaunders/ether/internal/appprefs"
)

// App settings (package appprefs): the playback and app choices Vela shows
// under Settings, kept per viewer on the server so they follow the viewer
// to every device. Vela reads and writes them over /vela/v0/app-settings,
// the owner from the viewer's console page, and the Jellyfin and Emby
// frontends read the ones their clients support.

// appSettingsHost is frontend.AppSettings, for the client frontends and
// the console.
type appSettingsHost struct{ a *App }

func (h appSettingsHost) AppSettings(ctx context.Context, viewerID int64) (appprefs.Reply, error) {
	doc, stored, err := appprefs.New(h.a.db).Get(ctx, viewerID)
	if err != nil {
		return appprefs.Reply{}, err
	}
	return appprefs.Reply{Settings: doc, Stored: stored}, nil
}

func (h appSettingsHost) AppSettingsMany(ctx context.Context, viewerIDs []int64) (map[int64]appprefs.Document, error) {
	docs, err := appprefs.New(h.a.db).GetMany(ctx, viewerIDs)
	if err != nil {
		return nil, err
	}
	for _, id := range viewerIDs {
		if _, ok := docs[id]; !ok {
			docs[id] = appprefs.Default()
		}
	}
	return docs, nil
}

func (h appSettingsHost) SaveAppSettings(ctx context.Context, viewerID int64, change json.RawMessage) (appprefs.Reply, error) {
	saved, err := appprefs.New(h.a.db).Save(ctx, viewerID, change)
	if err != nil {
		return appprefs.Reply{}, err
	}
	return appprefs.Reply{Settings: saved, Stored: true}, nil
}

func (h appSettingsHost) SaveFirstAppSettings(ctx context.Context, viewerID int64, settings json.RawMessage) (appprefs.Reply, error) {
	saved, err := appprefs.New(h.a.db).SaveFirst(ctx, viewerID, settings)
	if err != nil {
		return appprefs.Reply{}, err
	}
	return appprefs.Reply{Settings: saved, Stored: true}, nil
}
