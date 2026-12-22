package admin

import (
	"context"
	"net/http"

	artworkservice "github.com/braedonsaunders/ether/internal/artwork/service"
	"github.com/braedonsaunders/ether/internal/mediux"
)

type mediuxLibraryService interface {
	MediUXLibraryList(context.Context, int64) (any, error)
	MediUXLibraryLanguages(context.Context) (any, error)
	MediUXLibraryStart(context.Context, int64, artworkservice.MediUXLibraryOptions) (any, error)
	MediUXLibraryUpdate(context.Context, int64, string, MediUXLibraryUpdateRequest) (any, error)
	MediUXLibraryImage(context.Context, int64, string, string, bool) ([]byte, string, error)
}

type MediUXLibraryUpdateRequest struct {
	Action      string   `json:"action"`
	Excluded    []string `json:"excluded"`
	FeedUpdates bool     `json:"feedUpdates"`
}

type mediuxRouteGuard func(func(http.ResponseWriter, *http.Request, int64) error) http.HandlerFunc

func mediuxLibraryRoutes(api func(string, http.HandlerFunc), service mediuxLibraryService, owner, remote mediuxRouteGuard) {
	api("GET /api/artwork/mediux/libraries", owner(func(w http.ResponseWriter, r *http.Request, owner int64) error {
		result, err := service.MediUXLibraryList(r.Context(), owner)
		return mediuxJSON(w, result, err)
	}))
	api("GET /api/artwork/mediux/libraries/languages", remote(func(w http.ResponseWriter, r *http.Request, _ int64) error {
		result, err := service.MediUXLibraryLanguages(r.Context())
		return mediuxJSON(w, result, err)
	}))
	api("POST /api/artwork/mediux/libraries", remote(func(w http.ResponseWriter, r *http.Request, owner int64) error {
		var options artworkservice.MediUXLibraryOptions
		if err := mediuxDecode(w, r, &options, 4096); err != nil {
			return err
		}
		result, err := service.MediUXLibraryStart(r.Context(), owner, options)
		return mediuxJSON(w, result, err)
	}))
	api("POST /api/artwork/mediux/libraries/{job}", owner(func(w http.ResponseWriter, r *http.Request, owner int64) error {
		var body MediUXLibraryUpdateRequest
		if err := mediuxDecode(w, r, &body, 1024); err != nil {
			return err
		}
		switch body.Action {
		case "apply", "stop", "revert":
		default:
			return mediux.ErrInput
		}
		result, err := service.MediUXLibraryUpdate(r.Context(), owner, r.PathValue("job"), body)
		return mediuxJSON(w, result, err)
	}))
	api("GET /api/artwork/mediux/libraries/{job}/images/{key}", remote(func(w http.ResponseWriter, r *http.Request, owner int64) error {
		data, ct, err := service.MediUXLibraryImage(r.Context(), owner, r.PathValue("job"), r.PathValue("key"), r.URL.Query().Get("size") == "placeholder")
		return mediuxImage(w, data, ct, err)
	}))
}
