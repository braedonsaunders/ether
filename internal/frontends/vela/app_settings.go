package vela

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// appSettings is GET and PUT /vela/v0/app-settings: the signed-in viewer's
// app settings (package appprefs), the same on every device they use. GET
// answers {settings, stored}; stored is false until the viewer or the
// owner first saves them, so Vela can upload what a device already had. PUT
// takes {settings: {...any subset...}, idempotencyKey} and answers like GET.
// With firstUpload: true it writes only while nothing is stored, and otherwise
// answers what is stored, so a device's own settings never undo what the owner
// or another device saved after this one asked.
// Servers without app settings answer 404, and Vela keeps them per device.
func (i *instance) appSettings(w http.ResponseWriter, r *http.Request) {
	viewer, _, err := i.viewer(r)
	if err != nil {
		fail(w, err, r)
		return
	}
	if i.host.AppSettings == nil {
		problem(w, http.StatusNotFound, "not-found", "not_found")
		return
	}
	if r.Method != http.MethodPut {
		reply, err := i.host.AppSettings.AppSettings(r.Context(), viewer.ID)
		if err != nil {
			fail(w, err, r)
			return
		}
		send(w, http.StatusOK, reply)
		return
	}
	// PUT is not one of the methods the idempotency layer reads (POST,
	// PATCH, DELETE), so the body is still on the request: read it here,
	// as the other PUT routes do. Saving the same settings twice is harmless.
	var in struct {
		Settings    json.RawMessage `json:"settings"`
		FirstUpload bool            `json:"firstUpload"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	if dec.Decode(&in) != nil || len(in.Settings) == 0 || in.Settings[0] != '{' {
		problem(w, http.StatusBadRequest, "request", "invalid_request")
		return
	}
	save := i.host.AppSettings.SaveAppSettings
	if in.FirstUpload {
		save = i.host.AppSettings.SaveFirstAppSettings
	}
	reply, err := save(r.Context(), viewer.ID, in.Settings)
	var invalid frontend.AppSettingsInvalid
	switch {
	case errors.As(err, &invalid):
		problemMessage(w, http.StatusBadRequest, "request", "invalid_app_settings", string(invalid))
	case err != nil:
		fail(w, err, r)
	default:
		send(w, http.StatusOK, reply)
	}
}
