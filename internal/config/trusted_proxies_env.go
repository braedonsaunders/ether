package config

import (
	"os"
	"strings"
)

// TrustedProxiesEnv supplies the trusted reverse-proxy list for this process,
// so container and Kubernetes deployments behind a proxy (Traefik, Caddy,
// Nginx) can declare it without the console. Entries are IP addresses, CIDR
// ranges or host names, separated by commas or whitespace. When set it
// replaces Server.TrustedProxyCIDRs and is never written to config.json.
const TrustedProxiesEnv = "ETHER_TRUSTED_PROXIES"

// EnvTrustedProxies returns the ETHER_TRUSTED_PROXIES entries, or nil when the
// variable is unset or blank.
func EnvTrustedProxies() []string {
	fields := strings.FieldsFunc(os.Getenv(TrustedProxiesEnv), func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	})
	if len(fields) == 0 {
		return nil
	}
	return fields
}

// EffectiveTrustedProxyCIDRs is the trusted-proxy list Ether applies: the
// ETHER_TRUSTED_PROXIES entries when set, else the saved list. The result is
// a copy.
func (s Server) EffectiveTrustedProxyCIDRs() []string {
	if env := EnvTrustedProxies(); env != nil {
		return env
	}
	return append([]string(nil), s.TrustedProxyCIDRs...)
}
