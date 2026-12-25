package admin

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

// Kept titles store the name of their profile. So a save may not take a name away that
// they have without saying which profile they get (config.FormerProfile).

// profileUseTime bounds what a save waits for Keep.
const profileUseTime = 10 * time.Second

var (
	// errProfileUse asks for the counts before a save that takes a name away, or that
	// makes a former one a profile again, can be judged.
	errProfileUse = errors.New("admin: what is kept with the profiles is not known yet")
	// errProfileUnread refuses it when they cannot be read.
	errProfileUnread = errors.New("admin: what is kept with the profiles cannot be read")
)

// profileInUse refuses a save that takes away names that are in use.
type profileInUse struct{ uses []keep.ProfileUse }

func (e *profileInUse) Error() string {
	parts := make([]string, len(e.uses))
	for i, u := range e.uses {
		parts[i] = fmt.Sprintf("%q (%s)", u.Name, profileUseText(u))
	}
	return "These quality profiles would be gone, and titles are kept with them: " + strings.Join(parts, ", ") + ". Nothing was saved. Choose the profile that those titles get instead. If this page does not ask for one, reload it."
}

func profileUseText(u keep.ProfileUse) string {
	var out []string
	for _, n := range []struct {
		n         int
		one, many string
	}{{u.Titles, "film or episode", "films and episodes"}, {u.Shows, "show", "shows"}, {u.Imports, "title of an import", "titles of an import"}} {
		if n.n == 1 {
			out = append(out, "1 "+n.one)
		} else if n.n > 1 {
			out = append(out, fmt.Sprintf("%d %s", n.n, n.many))
		}
	}
	return strings.Join(out, ", ")
}

// ProfileMoves is what kept titles with a former profile's name get in its place.
func ProfileMoves(c config.Config) (out []keep.ProfileMove) {
	for _, f := range c.Quality.Leading() {
		out = append(out, keep.ProfileMove{From: f.From, To: f.To, Renamed: f.Renamed})
	}
	return out
}

func (h *Handler) keepStore() *keep.Store {
	if h.deps.Kept == nil {
		return nil
	}
	return h.deps.Kept.Store
}

// ProfileNames is the one step by which a save settles the names of the quality
// profiles. Whoever writes them saves through it: the settings API, an import of
// profiles, their sync and the assistant.
type ProfileNames struct {
	Store *keep.Store // nil: nothing is kept
}

// ProfileCounts is what is kept with each profile once the moves of the settings it was
// asked for are finished.
type ProfileCounts struct {
	asked bool
	moves []keep.ProfileMove
	uses  map[string]keep.ProfileUse
}

// Save runs try, which edits the settings and calls Settle in that same write. When
// Settle needs the counts, nothing is written; they are read outside the lock of the
// settings, and try runs again.
func (n ProfileNames) Save(try func(*ProfileCounts) error) error {
	var counts ProfileCounts
	for range 3 {
		err := try(&counts)
		if !errors.Is(err, errProfileUse) {
			return err
		}
		if err := n.count(&counts); err != nil {
			return fmt.Errorf("%w: %w", errProfileUnread, err)
		}
	}
	return errProfileUnread // the settings change all the time
}

// count finishes the moves and counts then. They are those of the settings that the
// save has read: on a cluster this server may not have them itself yet.
func (n ProfileNames) count(c *ProfileCounts) error {
	c.asked, c.uses = true, map[string]keep.ProfileUse{}
	if n.Store == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), profileUseTime)
	defer cancel()
	if err := n.Store.MoveProfiles(ctx, c.moves); err != nil {
		return err
	}
	uses, err := n.Store.ProfileUses(ctx)
	for _, u := range uses {
		c.uses[u.Name] = u
	}
	return err
}

// Settle watches the names of a save that is about to replace prev with next.
func (c *ProfileCounts) Settle(next *config.Config, prev config.Config) ([]FieldError, error) {
	if slices.ContainsFunc(next.Quality.Profiles, func(p core.QualityProfile) bool { return strings.TrimSpace(p.Name) == "" }) {
		return nil, nil // the validation refuses it, at its field
	}
	lost, back, err := next.SettleFormerProfiles(prev)
	var bad *config.ProfileNameError
	if errors.As(err, &bad) {
		return []FieldError{{Field: fmt.Sprintf("quality.formerProfiles[%d].%s", bad.Index, bad.Field), Message: bad.Message}}, nil
	} else if err != nil {
		return nil, err
	}
	if len(lost)+len(back) == 0 {
		return nil, nil
	}
	if moves := ProfileMoves(prev); !c.asked || !slices.Equal(moves, c.moves) {
		c.moves = moves
		return nil, errProfileUse
	}
	var refused profileInUse
	for _, name := range lost {
		if u, ok := c.uses[name]; ok {
			refused.uses = append(refused.uses, u)
		}
	}
	if len(refused.uses) > 0 {
		return nil, &refused
	}
	for _, name := range back {
		if _, ok := c.uses[name]; ok {
			return nil, errProfileUnread // written just now with the old name: it would get the new profile
		}
	}
	return nil, nil
}

const profileUnreadText = "Ether cannot tell just now what is kept with a quality profile whose name goes or comes back. Nothing was saved. Try again shortly."

// ProfileRefusal is the words of a save that the names refuse, or empty.
func ProfileRefusal(err error) string {
	var used *profileInUse
	switch {
	case errors.As(err, &used):
		return used.Error()
	case errors.Is(err, errProfileUnread):
		return profileUnreadText
	}
	return ""
}

// Follow gives kept titles the profile that took the place of theirs, after a save that
// left c. With an error it could not be done now, and Keep's leader does it.
func (n ProfileNames) Follow(c config.Config) error {
	if n.Store == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), profileUseTime)
	defer cancel()
	return n.Store.MoveProfiles(ctx, ProfileMoves(c))
}

// moveProfiles is Follow after a save of the settings. later: Keep's leader does it.
func (h *Handler) moveProfiles() (later bool) {
	if err := (ProfileNames{Store: h.keepStore()}).Follow(h.deps.Config.Read()); err != nil {
		h.log.Warn("admin: kept titles get their new profile later", "err", err)
		return true
	}
	return false
}

// writeProfileError answers a save that the names refuse, and reports whether it was one.
func writeProfileError(w http.ResponseWriter, err error) bool {
	var used *profileInUse
	switch {
	case errors.As(err, &used):
		profiles := make([]map[string]any, len(used.uses))
		for i, u := range used.uses {
			profiles[i] = profileUseJSON(u)
		}
		writeJSON(w, http.StatusConflict, map[string]any{"error": map[string]any{"code": "profile_in_use", "message": used.Error(), "profiles": profiles}})
	case errors.Is(err, errProfileUnread):
		writeError(w, http.StatusServiceUnavailable, "profile_use_unknown", profileUnreadText)
	default:
		return false
	}
	return true
}

func profileUseJSON(u keep.ProfileUse) map[string]any {
	return map[string]any{"name": u.Name, "titles": u.Titles, "shows": u.Shows, "imports": u.Imports}
}

// keptProfiles lists what is kept with each profile (GET /api/kept/profiles).
func (h *Handler) keptProfiles(r *http.Request, p keep.Principal) (any, error) {
	if len(r.URL.Query()) != 0 {
		return nil, errKeptInput
	}
	uses, err := h.deps.Kept.ProfileUses(r.Context(), p)
	out := make([]map[string]any, len(uses))
	for i, u := range uses {
		out[i] = profileUseJSON(u)
		out[i]["gone"] = u.Gone
	}
	return map[string]any{"profiles": out}, err
}
