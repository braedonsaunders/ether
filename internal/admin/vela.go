package admin

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"

	"github.com/braedonsaunders/ether/internal/veladist"
)

// VelaWordmark is the response returned when an owner uploads a Vela wordmark image.
type VelaWordmark struct {
	URL    string `json:"url"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
	Digest string `json:"digest"`
}

// ErrVelaWordmarkTooLarge indicates an uploaded Vela wordmark exceeds 512 KB.
var ErrVelaWordmarkTooLarge = errors.New("wordmark exceeds 512 KB")

// VelaWordmarkValidationError indicates an uploaded Vela wordmark failed format or dimension checks.
type VelaWordmarkValidationError struct {
	Message string
}

func (e *VelaWordmarkValidationError) Error() string { return e.Message }

// VelaWordmarkUploader is an optional capability on FrontendAdmin for persisting Vela wordmarks.
type VelaWordmarkUploader interface {
	UploadVelaWordmark(ctx context.Context, r io.Reader) (VelaWordmark, error)
}

// VelaAppIcon is the response returned when an owner uploads a square Vela PWA icon.
type VelaAppIcon struct {
	URL    string `json:"url"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
	Digest string `json:"digest"`
}

// ErrVelaAppIconTooLarge indicates an uploaded Vela app icon exceeds 512 KB.
var ErrVelaAppIconTooLarge = errors.New("app icon exceeds 512 KB")

// VelaAppIconValidationError indicates an uploaded Vela app icon failed format or dimension checks.
type VelaAppIconValidationError struct {
	Message string
}

func (e *VelaAppIconValidationError) Error() string { return e.Message }

// VelaAppIconUploader is an optional capability on FrontendAdmin for persisting Vela app icons.
type VelaAppIconUploader interface {
	UploadVelaIcon(ctx context.Context, r io.Reader) (VelaAppIcon, error)
}

func (h *Handler) velaRoutes(api func(string, http.HandlerFunc)) {
	for _, action := range []string{"status", "check", "install", "rollback"} {
		method := "POST"
		if action == "status" {
			method = "GET"
		}
		api(method+" /api/vela/"+action, func(w http.ResponseWriter, r *http.Request) {
			// Setup-open access is not sufficient: distribution actions require an owner.
			if !h.isOwner(r, tokenFromRequest(r)) {
				writeError(w, 403, "forbidden", "owner sign-in required")
				return
			}
			m := h.deps.Vela
			if m == nil {
				writeError(w, 503, "unavailable", "Vela distribution unavailable")
				return
			}
			var err error
			switch action {
			case "check":
				err = m.Check(r.Context())
			case "install":
				err = m.Install(r.Context())
			case "rollback":
				err = m.Rollback(r.Context())
			}
			if err != nil {
				if errors.Is(err, veladist.ErrManagedByEnvironment) {
					writeError(w, http.StatusForbidden, "managed_by_environment", err.Error())
					return
				}
				writeError(w, 409, "vela_action_failed", err.Error())
				return
			}
			writeJSON(w, 200, m.Status())
		})
	}
	api("POST /api/vela/notes", func(w http.ResponseWriter, r *http.Request) {
		if !h.isOwner(r, tokenFromRequest(r)) {
			writeError(w, 403, "forbidden", "owner sign-in required")
			return
		}
		m := h.deps.Vela
		if m == nil {
			writeError(w, 503, "unavailable", "Vela distribution unavailable")
			return
		}
		var body struct {
			Version string `json:"version"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON body")
			return
		}
		notes, err := m.Notes(r.Context(), body.Version)
		if errors.Is(err, veladist.ErrNotesNotFound) {
			writeError(w, http.StatusNotFound, "release_not_found", "release notes not found for this version")
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "notes_failed", "could not load release notes")
			return
		}
		writeJSON(w, 200, notes)
	})
	api("POST /api/frontends/vela/wordmark", h.handleVelaWordmark)
	api("POST /api/frontends/vela/icon", h.handleVelaIcon)
}

func (h *Handler) handleVelaWordmark(w http.ResponseWriter, r *http.Request) {
	if !h.isOwner(r, tokenFromRequest(r)) {
		writeError(w, http.StatusForbidden, "forbidden", "owner sign-in required")
		return
	}
	upload := h.deps.UploadVelaWordmark
	if upload == nil {
		if u, ok := h.deps.Frontends.(VelaWordmarkUploader); ok {
			upload = u.UploadVelaWordmark
		}
	}
	uploadVelaImage(w, r, "wordmark", upload, h.writeVelaWordmarkError)
}

func (h *Handler) writeVelaWordmarkError(w http.ResponseWriter, err error) {
	var maxErr *http.MaxBytesError
	var valErr *VelaWordmarkValidationError
	switch {
	case errors.Is(err, ErrVelaWordmarkTooLarge) || errors.As(err, &maxErr):
		writeError(w, http.StatusRequestEntityTooLarge, "too_large", "wordmark must be 512 KB or smaller")
	case errors.As(err, &valErr):
		writeError(w, http.StatusBadRequest, "invalid_wordmark", valErr.Message)
	default:
		h.log.Warn("vela wordmark upload", "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "the wordmark upload failed")
	}
}

func (h *Handler) handleVelaIcon(w http.ResponseWriter, r *http.Request) {
	if !h.isOwner(r, tokenFromRequest(r)) {
		writeError(w, http.StatusForbidden, "forbidden", "owner sign-in required")
		return
	}
	upload := h.deps.UploadVelaIcon
	if upload == nil {
		if u, ok := h.deps.Frontends.(VelaAppIconUploader); ok {
			upload = u.UploadVelaIcon
		}
	}
	uploadVelaImage(w, r, "app icon", upload, h.writeVelaIconError)
}

func (h *Handler) writeVelaIconError(w http.ResponseWriter, err error) {
	var maxErr *http.MaxBytesError
	var valErr *VelaAppIconValidationError
	switch {
	case errors.Is(err, ErrVelaAppIconTooLarge) || errors.As(err, &maxErr):
		writeError(w, http.StatusRequestEntityTooLarge, "too_large", "app icon must be 512 KB or smaller")
	case errors.As(err, &valErr):
		writeError(w, http.StatusBadRequest, "invalid_app_icon", valErr.Message)
	default:
		h.log.Warn("vela app icon upload", "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "the app icon upload failed")
	}
}

func uploadVelaImage[T any](w http.ResponseWriter, r *http.Request, label string,
	upload func(context.Context, io.Reader) (T, error), writeUploadError func(http.ResponseWriter, error)) {
	if upload == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", label+" storage unavailable")
		return
	}
	// Allow 64 KB of multipart framing in addition to the 512 KB image.
	r.Body = http.MaxBytesReader(w, r.Body, (512<<10)+(64<<10))
	var image io.Reader = r.Body
	if ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); ct == "multipart/form-data" {
		mr, err := r.MultipartReader()
		if err != nil {
			writeError(w, http.StatusBadRequest, "bad_upload", "send the "+label+" as a multipart file field")
			return
		}
		for {
			part, err := mr.NextPart()
			if err != nil {
				var maxErr *http.MaxBytesError
				if errors.As(err, &maxErr) {
					writeUploadError(w, err)
				} else {
					writeError(w, http.StatusBadRequest, "bad_upload", "the upload has no file field")
				}
				return
			}
			if part.FormName() == "file" {
				defer part.Close()
				image = part
				break
			}
			_ = part.Close()
		}
	}
	out, err := upload(r.Context(), image)
	if err != nil {
		writeUploadError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}
