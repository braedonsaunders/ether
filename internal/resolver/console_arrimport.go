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

// arrImportTimeout bounds one request, reading and planning together.
const arrImportTimeout = 45 * time.Second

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
	ctx, cancel := context.WithTimeout(r.Context(), arrImportTimeout)
	defer cancel()
	quality, ok := h.readArrQuality(ctx, w, r, false)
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
	if !decodeBody(w, r, &in) || !validArrImport(w, in.Profiles) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), arrImportTimeout)
	defer cancel()
	arr, _, ok := h.decodeArrQuality(ctx, w, r)
	if !ok {
		return
	}
	cfg := config.Config{Resolver: h.s.resolverCfg(), Quality: h.s.qualityCfg()}
	items := make([]arrImportPreview, 0, len(in.Profiles))
	for _, id := range in.Profiles {
		item := arrImportPreview{ID: id}
		if plan, err := arr.Plan(ctx, id, cfg); ctx.Err() != nil {
			arrImportStopped(w)
			return
		} else if err != nil {
			item.Error = importProblem(r, err)
		} else {
			if plan.Unusable != "" {
				plan.Unusable = localizeImportMessage(r, plan.Unusable, plan.Unusable)
			}
			item.Plan = &plan
			reserveProfileName(&cfg, plan.Profile.Name)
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
	ids := func() []string {
		out := make([]string, len(in.Profiles))
		for i, chosen := range in.Profiles {
			out[i] = chosen.ID
		}
		return out
	}
	if !decodeBody(w, r, &in) || !validArrImport(w, ids()) {
		return
	}
	if h.deps.SaveConfig == nil {
		consoleError(w, http.StatusNotImplemented, "not_implemented", "profile imports are not available")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), arrImportTimeout)
	defer cancel()
	arr, app, ok := h.decodeArrQuality(ctx, w, r)
	if !ok {
		return
	}
	cfg := config.Config{Resolver: h.s.resolverCfg(), Quality: h.s.qualityCfg()}
	plans, names := make([]QualityImportPlan, len(in.Profiles)), make([]string, len(in.Profiles))
	for i, chosen := range in.Profiles {
		plan, err := arr.Plan(ctx, chosen.ID, cfg)
		if ctx.Err() != nil {
			arrImportStopped(w)
			return
		}
		if err != nil {
			consoleError(w, http.StatusBadRequest, "invalid", importProblem(r, err))
			return
		}
		plans[i], names[i] = plan, cmpOr(strings.TrimSpace(chosen.Name), plan.Profile.Name)
		reserveProfileName(&cfg, names[i])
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
	h.deps.Logger.Info("quality profiles imported", "names", names, "app", app, "formatsAdded", added)
	consoleJSON(w, http.StatusOK, map[string]any{"names": names, "formatsAdded": added})
}

// reserveProfileName keeps the next plan from giving its profile this name too.
func reserveProfileName(cfg *config.Config, name string) {
	cfg.Quality.Profiles = append(slices.Clip(cfg.Quality.Profiles), core.QualityProfile{Name: name})
}

func validArrImport(w http.ResponseWriter, ids []string) bool {
	if len(ids) == 0 || len(ids) > maxArrImport {
		consoleError(w, http.StatusBadRequest, "invalid", "choose between 1 and 100 profiles")
		return false
	}
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if seen[id] {
			consoleError(w, http.StatusBadRequest, "invalid", "choose each profile once")
			return false
		}
		seen[id] = true
	}
	return true
}

func arrImportStopped(w http.ResponseWriter) {
	consoleError(w, http.StatusGatewayTimeout, "timeout", "Reading the profiles took too long.")
}

// decodeArrQuality reads profiles and formats and decodes them, once for all of
// the profiles of the request.
func (h *consoleAPI) decodeArrQuality(ctx context.Context, w http.ResponseWriter, r *http.Request) (*ArrImport, string, bool) {
	quality, ok := h.readArrQuality(ctx, w, r, true)
	if !ok {
		return nil, "", false
	}
	arr, err := quality.Decode()
	if err != nil {
		consoleError(w, http.StatusBadGateway, "upstream", importProblem(r, err))
		return nil, "", false
	}
	return arr, quality.App, true
}

func (h *consoleAPI) readArrQuality(ctx context.Context, w http.ResponseWriter, r *http.Request, formats bool) (ArrQuality, bool) {
	quality, err := ArrQuality{}, core.ErrNotFound
	if h.deps.ReadArrQuality != nil {
		quality, err = h.deps.ReadArrQuality(ctx, r.PathValue("connection"), formats)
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
