package mdblist

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

type notConnectedError struct{}

func (notConnectedError) Error() string      { return "mdblist: viewer not connected" }
func (notConnectedError) NotConnected() bool { return true }

// WatchlistCatalog resolves TMDB keys to full catalogue titles.
type WatchlistCatalog interface {
	StoredTitle(context.Context, core.RatingKey) (*core.Title, error)
	Get(context.Context, core.RatingKey) (*core.Title, error)
}

// WatchlistSource adapts MDBList's /watchlist/items endpoint to watchlist.Source.
type WatchlistSource struct {
	Client   Client
	Tokens   TokenStore
	Catalog  WatchlistCatalog
	OwnerKey func(context.Context, int64) string
}

type watchlistItem struct {
	ID        json.Number `json:"id"`
	TMDBID    json.Number `json:"tmdb_id"`
	TMDBIDAlt json.Number `json:"tmdbid"`
	IDs       struct {
		TMDB json.Number `json:"tmdb"`
	} `json:"ids"`
	IMDB        string      `json:"imdb_id"`
	IMDBAlt     string      `json:"imdb"`
	TVDB        json.Number `json:"tvdb_id"`
	TVDBAlt     json.Number `json:"tvdbid"`
	Title       string      `json:"title"`
	MediaType   string      `json:"mediatype"`
	Type        string      `json:"type"`
	ReleaseYear json.Number `json:"release_year"`
	Year        json.Number `json:"year"`
}

func (w *WatchlistSource) apiKeyFor(ctx context.Context, userID int64) (string, error) {
	if w.Tokens.DB != nil && w.Tokens.Sealer != nil {
		grant, err := w.Tokens.Load(ctx, userID)
		if err == nil && strings.TrimSpace(grant.APIKey) != "" {
			return strings.TrimSpace(grant.APIKey), nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
	}
	if w.OwnerKey != nil {
		if key := strings.TrimSpace(w.OwnerKey(ctx, userID)); key != "" {
			return key, nil
		}
	}
	return "", notConnectedError{}
}

// Watchlist returns movies and shows on the viewer's MDBList Watchlist.
func (w *WatchlistSource) Watchlist(ctx context.Context, userID int64, limit int) ([]core.Title, error) {
	if limit <= 0 {
		limit = 200
	}
	apiKey, err := w.apiKeyFor(ctx, userID)
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("offset", "0")
	q.Set("limit", strconv.Itoa(limit))
	var raw json.RawMessage
	if err := w.Client.request(ctx, http.MethodGet, "/watchlist/items", apiKey, q, nil, &raw); err != nil {
		return nil, err
	}
	items, err := decodeWatchlistItems(raw)
	if err != nil {
		return nil, err
	}
	out := make([]core.Title, 0, min(len(items), limit))
	seen := make(map[core.RatingKey]bool, len(items))
	for _, it := range items {
		if len(out) >= limit {
			break
		}
		typ, ok := watchlistMediaType(it)
		if !ok {
			continue
		}
		tmdbID := firstPositiveInt64(it.TMDBID, it.TMDBIDAlt, it.IDs.TMDB, it.ID)
		if tmdbID <= 0 {
			continue
		}
		key := core.MovieKey(tmdbID)
		if typ == core.TypeShow {
			key = core.ShowKey(tmdbID)
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		if w.Catalog != nil {
			stored, _ := w.Catalog.StoredTitle(ctx, key)
			if stored == nil || stored.Released.IsZero() {
				if fetched, err := w.Catalog.Get(ctx, key); err == nil && fetched != nil {
					stored = fetched
				}
			}
			if stored != nil {
				out = append(out, *stored)
				continue
			}
		}
		imdb := strings.TrimSpace(it.IMDB)
		if imdb == "" {
			imdb = strings.TrimSpace(it.IMDBAlt)
		}
		out = append(out, core.Title{
			Key:   key,
			Type:  typ,
			Title: strings.TrimSpace(it.Title),
			Year:  int(firstPositiveInt64(it.ReleaseYear, it.Year)),
			IDs: core.IDs{
				TMDB: tmdbID,
				IMDB: imdb,
				TVDB: firstPositiveInt64(it.TVDB, it.TVDBAlt),
			},
		})
	}
	return out, nil
}

func decodeWatchlistItems(raw []byte) ([]watchlistItem, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var list []watchlistItem
	if err := json.Unmarshal(raw, &list); err == nil && list != nil {
		return list, nil
	}
	var obj struct {
		Movies []watchlistItem `json:"movies"`
		Shows  []watchlistItem `json:"shows"`
		Items  []watchlistItem `json:"items"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, err
	}
	for i := range obj.Movies {
		if obj.Movies[i].MediaType == "" && obj.Movies[i].Type == "" {
			obj.Movies[i].MediaType = "movie"
		}
	}
	for i := range obj.Shows {
		if obj.Shows[i].MediaType == "" && obj.Shows[i].Type == "" {
			obj.Shows[i].MediaType = "show"
		}
	}
	out := make([]watchlistItem, 0, len(obj.Items)+len(obj.Movies)+len(obj.Shows))
	out = append(out, obj.Items...)
	out = append(out, obj.Movies...)
	out = append(out, obj.Shows...)
	return out, nil
}

func watchlistMediaType(it watchlistItem) (core.MediaType, bool) {
	raw := strings.ToLower(strings.TrimSpace(it.MediaType))
	if raw == "" {
		raw = strings.ToLower(strings.TrimSpace(it.Type))
	}
	switch raw {
	case "movie", "movies":
		return core.TypeMovie, true
	case "show", "shows", "tv", "series":
		return core.TypeShow, true
	default:
		return "", false
	}
}

func firstPositiveInt64(nums ...json.Number) int64 {
	for _, num := range nums {
		if n, err := num.Int64(); err == nil && n > 0 {
			return n
		}
	}
	return 0
}
