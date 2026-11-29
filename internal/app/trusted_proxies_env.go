package app

import (
	"log/slog"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/identity"
)

// warnInvalidEnvTrustedProxies logs ETHER_TRUSTED_PROXIES entries that are not
// an IP address, CIDR range or host name. The console cannot correct them, so
// the log is the only place an owner learns that an entry is ignored.
func warnInvalidEnvTrustedProxies(log *slog.Logger) {
	for _, entry := range config.EnvTrustedProxies() {
		if err := identity.ValidateProxyEntry(entry); err != nil {
			log.Warn("ignoring an invalid "+config.TrustedProxiesEnv+" entry", "entry", entry, "err", err)
		}
	}
}
