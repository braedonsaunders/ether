package watchlist

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

type plexWatchlistItem struct {
	// Declare both keys so a lowercase guid never decodes into the external IDs.
	PlexGUID  string `json:"guid"`
	RatingKey string `json:"ratingKey"`
	Key       string `json:"key"`
	Type      string `json:"type"`
	Guid      []struct {
		ID string `json:"id"`
	} `json:"Guid"`
}

type plexWatchlistPage struct {
	TotalSize int                 `json:"totalSize"`
	Metadata  []plexWatchlistItem `json:"Metadata"`
}

func (s *Service) plexWatchlistPage(ctx context.Context, token, path string) (*plexWatchlistPage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(s.o.PlexBaseURL, "/")+path, nil)
	if err != nil {
		return nil, errors.New("Plex watchlist URL invalid")
	}
	req.Header.Set("X-Plex-Token", token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Plex-Product", "Ether")
	if s.o.ClientIdentifier != "" {
		req.Header.Set("X-Plex-Client-Identifier", s.o.ClientIdentifier)
	}
	resp, err := s.o.Client.Do(req)
	if err != nil {
		return nil, errors.New("Plex watchlist request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound && strings.HasPrefix(path, "/library/metadata/") {
		return nil, core.ErrNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Plex watchlist: HTTP %d (viewer account authorization may be required)", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, (4<<20)+1))
	if err != nil || len(data) > 4<<20 {
		return nil, errors.New("Plex watchlist response unreadable or too large")
	}
	var envelope struct {
		MediaContainer *plexWatchlistPage `json:"MediaContainer"`
	}
	if json.Unmarshal(data, &envelope) != nil || envelope.MediaContainer == nil {
		return nil, errors.New("Plex watchlist response invalid")
	}
	return envelope.MediaContainer, nil
}

// plex uses only an account token supplied by the authenticated token source.
// A server share token is not an account token and a friend has no implicit grant.
func (s *Service) plex(ctx context.Context, token string) ([]core.Title, error) {
	out := []core.Title{}
	for start := 0; start < 2000; {
		page, err := s.plexWatchlistPage(ctx, token, "/library/sections/watchlist/all?includeGuids=1&X-Plex-Container-Start="+strconv.Itoa(start)+"&X-Plex-Container-Size=100")
		if err != nil {
			return nil, err
		}
		for _, item := range page.Metadata {
			title, err := s.resolvePlexWatchlistItem(ctx, token, item)
			if err != nil {
				// An outage cannot turn an upstream entry into an authoritative removal.
				return nil, fmt.Errorf("Plex watchlist metadata: %w", err)
			}
			if title != nil {
				out = append(out, *title)
			}
		}
		n := len(page.Metadata)
		total := page.TotalSize
		if total > 0 {
			if start+n >= total {
				return out, nil
			}
			if n == 0 {
				return nil, errors.New("Plex watchlist ended before its reported total")
			}
		} else if n < 100 {
			return out, nil
		}
		start += n
	}
	return nil, errors.New("Plex watchlist exceeds 2000-item safety limit; previous snapshot preserved")
}

// Discover can omit external IDs from the list even with includeGuids set.
// Request only the missing metadata, with the same viewer's credentials.
func (s *Service) resolvePlexWatchlistItem(ctx context.Context, token string, item plexWatchlistItem) (*core.Title, error) {
	kind := core.MediaType(item.Type)
	if kind != core.TypeMovie && kind != core.TypeShow {
		return nil, nil
	}
	if len(item.Guid) == 0 {
		key := item.RatingKey
		if key == "" {
			path, _ := strings.CutPrefix(item.Key, "/library/metadata/")
			key = strings.TrimSuffix(path, "/children")
		}
		if guidKey, ok := strings.CutPrefix(item.PlexGUID, "plex://"+item.Type+"/"); ok {
			key = guidKey
		}
		if len(key) != 24 {
			return nil, nil
		}
		if _, err := hex.DecodeString(key); err != nil {
			return nil, nil
		}
		page, err := s.plexWatchlistPage(ctx, token, "/library/metadata/"+key+"?includeGuids=1")
		if errors.Is(err, core.ErrNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if len(page.Metadata) != 1 || page.Metadata[0].Type != item.Type {
			return nil, nil
		}
		item = page.Metadata[0]
	}
	for _, guid := range item.Guid {
		source, id, ok := strings.Cut(guid.ID, "://")
		if !ok || id == "" {
			continue
		}
		var title *core.Title
		var err error
		switch source {
		case "tmdb":
			tmdbID, parseErr := strconv.ParseInt(id, 10, 64)
			if parseErr != nil || tmdbID <= 0 {
				continue
			}
			key := core.MovieKey(tmdbID)
			if kind == core.TypeShow {
				key = core.ShowKey(tmdbID)
			}
			title, err = s.o.Catalog.Get(ctx, key)
		case "imdb", "tvdb":
			if source == "tvdb" {
				if tvdbID, parseErr := strconv.ParseInt(id, 10, 64); parseErr != nil || tvdbID <= 0 {
					continue
				}
			}
			if catalog, ok := s.o.Catalog.(typedExternalCatalog); ok {
				title, err = catalog.ByExternalIDForType(ctx, source, id, kind)
			}
			if title == nil && (err == nil || errors.Is(err, core.ErrNotFound)) {
				title, err = s.o.Catalog.ByExternalID(ctx, source, id)
			}
		}
		if err != nil && !errors.Is(err, core.ErrNotFound) {
			return nil, err
		}
		if err == nil && title != nil && title.Type == kind {
			return title, nil
		}
	}
	return nil, nil
}
