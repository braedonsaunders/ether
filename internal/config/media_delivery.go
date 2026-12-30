package config

import (
	"fmt"
	"log/slog"
	"slices"
	"strings"
)

// Media delivery modes for direct-play file requests.
const (
	DeliveryRelay    = "relay"
	DeliveryAuto     = "auto"
	DeliveryRedirect = "redirect"
)

// MediaDeliveryProvidersEnv chooses delivery for single debrid services, as
// "premiumize=redirect,realdebrid=relay".
const MediaDeliveryProvidersEnv = "ETHER_MEDIA_DELIVERY_PROVIDERS"

// DebridDirectLinkKinds are the debrid services whose download link may be
// given to a player, when the link itself carries no credential. Every other
// service's files play through Ether.
var DebridDirectLinkKinds = []string{DebridRealDebrid, DebridTorBox, DebridAllDebrid, DebridPremiumize, DebridDebridge}

// SendsDirect reports a mode that may hand a player the source's own address.
func SendsDirect(mode string) bool {
	return mode == DeliveryAuto || mode == DeliveryRedirect
}

// DirectMediaEnabled reports whether any file may go straight to a player.
func (s Server) DirectMediaEnabled() bool {
	for _, mode := range s.MediaDeliveryProviders {
		if SendsDirect(mode) {
			return true
		}
	}
	return SendsDirect(s.MediaDelivery)
}

// MediaDeliveryFor is how files of one debrid service are delivered; kind is
// "" for a file no debrid service holds. chosen reports a mode set for that
// service itself, which counts over the server's.
func (s Server) MediaDeliveryFor(kind string) (mode string, chosen bool) {
	if mode := s.MediaDeliveryProviders[kind]; mode != "" {
		return mode, true
	}
	return s.MediaDelivery, false
}

func validDeliveryMode(mode string) bool { return mode == DeliveryRelay || SendsDirect(mode) }

// parseMediaDeliveryProviders reads the environment's list. A name Ether does
// not know is left out with a warning; a mode it does not know is refused, as
// ETHER_MEDIA_DELIVERY refuses one.
func parseMediaDeliveryProviders(raw string) (map[string]string, error) {
	modes := map[string]string{}
	for entry := range strings.SplitSeq(raw, ",") {
		if entry = strings.ToLower(strings.TrimSpace(entry)); entry == "" {
			continue
		}
		kind, mode, found := strings.Cut(entry, "=")
		kind, mode = strings.TrimSpace(kind), strings.TrimSpace(mode)
		if !found {
			return nil, fmt.Errorf("%s: expected provider=mode, separated by commas", MediaDeliveryProvidersEnv)
		}
		if !slices.Contains(DebridKinds, kind) {
			slog.Warn("config: an unknown debrid service is ignored", "variable", MediaDeliveryProvidersEnv, "service", kind)
			continue
		}
		if !validDeliveryMode(mode) {
			return nil, fmt.Errorf("%s: %s: expected relay, auto, or redirect", MediaDeliveryProvidersEnv, kind)
		}
		if SendsDirect(mode) && !slices.Contains(DebridDirectLinkKinds, kind) {
			slog.Warn("config: this service's files always play through Ether", "variable", MediaDeliveryProvidersEnv, "service", kind)
		}
		modes[kind] = mode
	}
	return modes, nil
}

// migrateMediaDelivery moves a saved choice out of the Plex section and drops
// an empty server.mediaDelivery so the "auto" default takes effect.
func migrateMediaDelivery(doc map[string]any) bool {
	changed := false
	server, _ := doc["server"].(map[string]any)
	if server != nil {
		if raw, present := server["mediaDelivery"]; present {
			if current, ok := raw.(string); ok && current == "" {
				delete(server, "mediaDelivery")
				changed = true
			}
		}
	}
	plex, _ := doc["plex"].(map[string]any)
	value, ok := plex["delivery"]
	if !ok {
		return changed
	}
	delete(plex, "delivery")
	mode, _ := value.(string)
	if mode != DeliveryRelay && mode != DeliveryRedirect {
		return true
	}
	if server == nil {
		server = make(map[string]any)
		doc["server"] = server
	}
	if current, _ := server["mediaDelivery"].(string); current == "" {
		server["mediaDelivery"] = value
	}
	return true
}
