package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"

	"github.com/braedonsaunders/ether/internal/safefetch"
)

const querySecretKey = "_ether_query_secret"

var querySecretName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)
var errQuerySecret = errors.New("plugins: request sign-in unavailable")

// HasQuerySecret identifies a host-only query reference on a serialized URL.
func HasQuerySecret(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Query().Has(querySecretKey)
}

// QuerySecretTransport expands the reference only at the outbound request.
// Callers retain the original URL for caches, diagnostics and responses.
func (m *Manager) QuerySecretTransport(pluginID string, base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return querySecretTransport{host: &host{m: m, plugin: pluginID}, base: base}
}

type querySecretTransport struct {
	host *host
	base http.RoundTripper
}

func (h *host) queryWithSecret(ctx context.Context, target *url.URL) (url.Values, error) {
	q := target.Query()
	names := q[querySecretKey]
	if len(names) != 1 || !querySecretName.MatchString(names[0]) || target.User != nil {
		return nil, errQuerySecret
	}
	if err := h.allowNetworkURL(ctx, target); err != nil {
		return nil, err
	}
	secret, err := h.SecretGet(ctx, names[0])
	if err != nil {
		return nil, errQuerySecret
	}
	var credential struct {
		Origin string            `json:"origin"`
		Query  map[string]string `json:"query"`
	}
	if json.Unmarshal([]byte(secret), &credential) != nil || !safefetch.SameOrigin(credential.Origin, target.String()) ||
		len(credential.Query) == 0 || len(credential.Query) > 16 {
		return nil, errQuerySecret
	}
	q.Del(querySecretKey)
	for name, value := range credential.Query {
		if !querySecretName.MatchString(name) || name == querySecretKey || q.Has(name) {
			return nil, errQuerySecret
		}
		q.Set(name, value)
	}
	return q, nil
}

func (t querySecretTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if !req.URL.Query().Has(querySecretKey) {
		return t.base.RoundTrip(req)
	}
	ctx := req.Context()
	q, err := t.host.queryWithSecret(ctx, req.URL)
	if err != nil {
		return nil, err
	}
	wire := req.Clone(ctx)
	wire.Header.Del("Referer")
	wire.URL.RawQuery = q.Encode()
	resp, err := t.base.RoundTrip(wire)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errQuerySecret
	}
	// A redirect can reflect the query into Location or a subsequent request.
	if resp.StatusCode >= 300 && resp.StatusCode < 400 && resp.StatusCode != http.StatusNotModified {
		resp.Body.Close()
		return nil, errQuerySecret
	}
	resp.Request = req
	resp.Header.Del("Location")
	resp.Header.Del("Content-Location")
	resp.Header.Del("Set-Cookie")
	return resp, nil
}
