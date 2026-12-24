package resolver

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// maxArrImport bounds the profiles of one import.
const maxArrImport = 100

// ArrConnection is a Radarr or Sonarr profiles can be imported from.
type ArrConnection struct {
	ID   string `json:"id"`
	App  string `json:"app"`
	Name string `json:"name"`
}

// arrImportPreview is one of the chosen profiles: its plan, or why there is
// none.
type arrImportPreview struct {
	ID    string             `json:"id"`
	Plan  *QualityImportPlan `json:"plan,omitempty"`
	Error string             `json:"error,omitempty"`
}

func (h *consoleAPI) arrConnections(w http.ResponseWriter, _ *http.Request) {
	items := []ArrConnection{}
	if h.deps.ArrConnections != nil {
		items = h.deps.ArrConnections()
	}
	consoleJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *consoleAPI) arrProfiles(w http.ResponseWriter, r *http.Request) {
	quality, ok := h.readArrQuality(w, r)
	if !ok {
		return
	}
	items, err := quality.List()
	if err != nil {
		consoleError(w, http.StatusBadGateway, "upstream", importProblem(r, err))
		return
	}
	consoleJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *consoleAPI) previewArrImport(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Profiles []string `json:"profiles"`
	}
	if !decodeBody(w, r, &in) || !validArrImport(w, len(in.Profiles)) {
		return
	}
	quality, ok := h.readArrQuality(w, r)
	if !ok {
		return
	}
	cfg := config.Config{Resolver: h.s.resolverCfg(), Quality: h.s.qualityCfg()}
	items := make([]arrImportPreview, 0, len(in.Profiles))
	for _, id := range in.Profiles {
		item := arrImportPreview{ID: id}
		if plan, err := quality.Plan(id, cfg); err != nil {
			item.Error = importProblem(r, err)
		} else {
			if plan.Unusable != "" {
				plan.Unusable = localizeImportMessage(r, plan.Unusable, plan.Unusable)
			}
			item.Plan = &plan
			// The next one gets another name than this one.
			cfg.Quality.Profiles = append(slices.Clip(cfg.Quality.Profiles), core.QualityProfile{Name: plan.Profile.Name})
		}
		items = append(items, item)
	}
	consoleJSON(w, http.StatusOK, map[string]any{"items": items})
}

// applyArrImport adds all of the chosen profiles, or none.
func (h *consoleAPI) applyArrImport(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Profiles []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"profiles"`
	}
	if !decodeBody(w, r, &in) || !validArrImport(w, len(in.Profiles)) {
		return
	}
	if h.deps.SaveConfig == nil {
		consoleError(w, http.StatusNotImplemented, "not_implemented", "profile imports are not available")
		return
	}
	quality, ok := h.readArrQuality(w, r)
	if !ok {
		return
	}
	cfg := config.Config{Resolver: h.s.resolverCfg(), Quality: h.s.qualityCfg()}
	plans, names := make([]QualityImportPlan, len(in.Profiles)), make([]string, len(in.Profiles))
	for i, chosen := range in.Profiles {
		plan, err := quality.Plan(chosen.ID, cfg)
		if err != nil {
			consoleError(w, http.StatusBadRequest, "invalid", importProblem(r, err))
			return
		}
		plans[i], names[i] = plan, cmpOr(strings.TrimSpace(chosen.Name), plan.Profile.Name)
	}
	at, added := 0, 0
	err := h.deps.SaveConfig(func(c *config.Config) error {
		before := len(c.Resolver.CustomFormats)
		for i, plan := range plans {
			at = i
			if err := plan.Apply(c, names[i]); err != nil {
				return err
			}
		}
		added = len(c.Resolver.CustomFormats) - before
		return nil
	})
	if err != nil {
		h.importSaveFail(w, r, err, names[at], plans[at].Unusable)
		return
	}
	h.deps.Logger.Info("quality profiles imported", "names", names, "app", quality.App, "formatsAdded", added)
	consoleJSON(w, http.StatusOK, map[string]any{"names": names, "formatsAdded": added})
}

func validArrImport(w http.ResponseWriter, n int) bool {
	if n == 0 || n > maxArrImport {
		consoleError(w, http.StatusBadRequest, "invalid", "choose between 1 and 100 profiles")
		return false
	}
	return true
}

func (h *consoleAPI) readArrQuality(w http.ResponseWriter, r *http.Request) (ArrQuality, bool) {
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	quality, err := ArrQuality{}, core.ErrNotFound
	if h.deps.ReadArrQuality != nil {
		quality, err = h.deps.ReadArrQuality(ctx, r.PathValue("connection"))
	}
	switch {
	case errors.Is(err, core.ErrNotFound):
		consoleError(w, http.StatusNotFound, "not_found", "no such Radarr or Sonarr connection")
	case err != nil:
		h.deps.Logger.Warn("quality profile import: connection could not be read", "err", err)
		consoleError(w, http.StatusBadGateway, "upstream", err.Error()+".")
	default:
		return quality, true
	}
	return ArrQuality{}, false
}
