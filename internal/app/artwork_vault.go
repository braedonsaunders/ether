package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"

	"github.com/braedonsaunders/ether/internal/store"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
)

func (a *App) registerArtworkStorage(mux *route.Mux) {
	mux.HandleFunc("GET /artwork", func(w http.ResponseWriter, r *http.Request) {
		storage, err := a.images.ArtworkStorage(r.Context())
		if err != nil {
			http.Error(w, "Could not read artwork storage", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(storage)
	})
	mux.HandleFunc("PUT /artwork", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			FixedBytes *int64 `json:"fixedBytes"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&body) != nil ||
			body.FixedBytes == nil || *body.FixedBytes < 0 || *body.FixedBytes > 1<<50 {
			http.Error(w, "Choose a valid artwork budget", http.StatusBadRequest)
			return
		}
		storage, err := a.images.ArtworkStorage(r.Context())
		if err != nil {
			http.Error(w, "Could not read artwork storage", http.StatusServiceUnavailable)
			return
		}
		if storage.Locked {
			http.Error(w, "The artwork budget is set by the environment", http.StatusConflict)
			return
		}
		if err := a.images.SetArtworkBudget(r.Context(), *body.FixedBytes); err != nil {
			http.Error(w, "Could not save artwork budget", http.StatusInternalServerError)
			return
		}
		a.invalidateCacheSnapshots()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /artwork/clear-working", func(w http.ResponseWriter, r *http.Request) {
		err := a.images.ClearWorkingArtwork(r.Context())
		a.invalidateCacheSnapshots()
		if err != nil {
			http.Error(w, "Could not clear working artwork", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

func (a *App) keepArtwork(ctx context.Context, key core.RatingKey) bool {
	switch key.Kind() {
	case core.KindCollection, core.KindSmart:
		return true
	}
	if a.db == nil {
		return false
	}
	parent := key
	if key.Kind() == core.KindSeason {
		parent = key.Parent()
	}
	if key.Kind() == core.KindEpisode {
		parent = key.Parent().Parent()
	}
	var pending bool
	for _, candidate := range [2]core.RatingKey{key, parent} {
		if _, found := store.PendingBookkeeping(a.db, homeArtworkKey(candidate)); found {
			pending = true
			break
		}
	}
	var shown bool
	err := a.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM artwork_home_titles WHERE key IN (?,?))`, key, parent).Scan(&shown)
	if pending || err == nil && shown {
		return true
	}
	return (a.catalog != nil && a.catalog.HasArrTitle(ctx, key, parent)) ||
		(a.state != nil && a.state.HasViewingActivity(ctx, key, parent)) ||
		(a.watchlist != nil && a.watchlist.ContainsForAnyViewer(ctx, key, parent)) ||
		(a.collections != nil && a.collections.HasStoredMember(ctx, key, parent))
}

// rememberHomeArtwork records source membership only. The image itself is
// fetched when a client asks for it.
func (a *App) rememberHomeArtwork(_ context.Context, rows []frontend.Row) {
	if a.images == nil || a.db == nil {
		return
	}
	keys := make(map[core.RatingKey]struct{})
	for _, row := range rows {
		for _, title := range row.Items {
			keys[title.Key] = struct{}{}
		}
		for _, entry := range row.Entries {
			if entry.Title != nil {
				keys[entry.Title.Key] = struct{}{}
			}
		}
	}
	for key := range keys {
		if key != 0 {
			store.QueueBookkeeping(a.db, homeArtworkKey(key), store.BookkeepingWrite{
				Apply: func(ctx context.Context, tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, `INSERT INTO artwork_home_titles(key) VALUES(?) ON CONFLICT(key) DO NOTHING`, key)
					return err
				},
			})
		}
	}
}

func homeArtworkKey(key core.RatingKey) store.BookkeepingKey {
	return store.BookkeepingKey{Kind: "Home artwork membership", ID: key.String()}
}
