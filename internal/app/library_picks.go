package app

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func (a *App) addLibraryPicks(ctx context.Context, lib core.Library, keys []core.RatingKey) error {
	if !lib.AcceptsPickedTitles() || len(keys) == 0 || len(keys) > 100 {
		return core.ErrUnsupported
	}
	resolved := make([]core.RatingKey, 0, len(keys))
	for _, key := range keys {
		if !key.IsTitleKey() ||
			lib.MediaType == core.TypeMovie && key.Kind() != core.KindMovie ||
			lib.MediaType == core.TypeShow && key.Kind() != core.KindShow {
			return core.ErrUnsupported
		}
		// Search may have returned only a provider summary. Resolve it before
		// recording membership so the library's local browse can read the title.
		title, err := a.catalog.Get(ctx, key)
		if errors.Is(err, core.ErrNotFound) {
			// An unreleased title can be picked now and appear when eligible.
			title, err = a.catalog.StoredTitle(ctx, key)
		}
		if err != nil {
			return err
		}
		if title == nil || title.Adult || title.Type != lib.MediaType || (title.IDs.TMDB <= 0 && title.Key.TMDB() <= 0) {
			return core.ErrNotFound
		}
		resolved = append(resolved, title.Key)
	}
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if lib.Source == core.LibraryCollection {
		if a.collections == nil {
			return core.ErrNotAvailable
		}
		id, err := collections.AddExplicitTitles(ctx, tx, strconv.FormatInt(lib.CollectionID, 10), resolved)
		if err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		a.collections.TitleMatchesChanged([]int64{id})
		a.background.start(func(work context.Context) {
			work, cancel := context.WithTimeout(work, 2*time.Minute)
			defer cancel()
			if _, err := a.collections.Rebuild(work, strconv.FormatInt(id, 10)); err != nil {
				a.log.DebugContext(work, "library pick: collection rebuild", "collection", id, "error", err)
				return
			}
			a.catalog.CatalogueSourcesChanged()
		})
		return nil
	}
	for _, key := range resolved {
		if _, err := tx.ExecContext(ctx, `INSERT INTO libraries_catalogue_members(source_id,key)
			VALUES(?,?) ON CONFLICT DO NOTHING`, core.ManualMembershipSource(lib.ID), int64(key)); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	a.catalog.CatalogueSourcesChanged()
	return nil
}

func (c *librariesConsole) handleAddLibraryTitle(w http.ResponseWriter, r *http.Request) {
	lib, ok := c.library(w, r)
	if !ok {
		return
	}
	key, err := core.ParseRatingKey(r.PathValue("key"))
	if err != nil {
		libError(w, http.StatusBadRequest, "Invalid title")
		return
	}
	if err := c.app.addLibraryPicks(r.Context(), lib, []core.RatingKey{key}); err != nil {
		status := libErrStatus(err)
		if errors.Is(err, core.ErrUnsupported) {
			status = http.StatusBadRequest
		}
		libError(w, status, "Could not add the title to this library")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *surfaceExperience) PickableLibraries(ctx context.Context, viewer *core.Viewer) ([]frontend.View, error) {
	if !mayPickLibraryTitles(viewer) || s.pluginLibs == nil {
		return nil, nil
	}
	libs, err := s.pluginLibs.Libraries(ctx)
	if err != nil {
		return nil, err
	}
	var views []frontend.View
	for _, lib := range libs {
		if _, _, published := presentLibraryForProtocol(lib.Present, s.protocol, lib.MediaType); published &&
			lib.AcceptsPickedTitles() && !lib.Hidden && viewer.AllowsLibrary(lib.ID) {
			views = append(views, frontend.View{LibraryID: lib.ID, Name: lib.Name, Type: lib.MediaType})
		}
	}
	return views, nil
}

func mayPickLibraryTitles(viewer *core.Viewer) bool {
	return viewer != nil && viewer.IsOwner && !viewer.Delegated
}

func (s *surfaceExperience) AddLibraryTitles(ctx context.Context, viewer *core.Viewer, dev core.Device, id core.LibraryID, keys []core.RatingKey) error {
	if len(keys) == 0 || len(keys) > 100 {
		return core.ErrUnsupported
	}
	if !mayPickLibraryTitles(viewer) || s.pickLibraryTitles == nil || s.pluginLibs == nil || !viewer.AllowsLibrary(id) {
		return core.ErrUnauthorized
	}
	lib, err := s.pluginLibs.Library(ctx, id)
	if err != nil || lib.Hidden || !lib.AcceptsPickedTitles() {
		return core.ErrNotFound
	}
	if _, _, published := presentLibraryForProtocol(lib.Present, s.protocol, lib.MediaType); !published {
		return core.ErrNotFound
	}
	for _, key := range keys {
		if _, err := s.Item(ctx, frontend.ItemRequest{Viewer: viewer, Device: dev, Key: key}); err != nil {
			return err
		}
	}
	return s.pickLibraryTitles(ctx, lib, keys)
}
