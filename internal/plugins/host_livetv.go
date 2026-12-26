package plugins

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"github.com/braedonsaunders/ether/internal/plugins/wasm"
)

const liveTVRefPrefix = "livetv-ref://"

func liveTVSourcesAllowedPath(p string) bool {
	p, _, _ = strings.Cut(strings.TrimSpace(p), "?")
	if p == "" || wasm.LiveTVSyncPath(p) {
		return true
	}
	return p == "/ether/options" || strings.HasPrefix(p, "/ether/options/") ||
		p == "/ether/view" || strings.HasPrefix(p, "/ether/view/") ||
		p == "/ether/configure" || p == "/ether/test" || p == "/ether/event" ||
		strings.HasPrefix(p, "/ether/v1/live/") ||
		strings.HasPrefix(p, "/ether/job/") ||
		strings.HasPrefix(p, "/ether/action/") ||
		strings.HasPrefix(p, "/ether/v1/flow-actions/")
}

func liveTVChannelsAllowedPath(p string) bool {
	p, _, _ = strings.Cut(strings.TrimSpace(p), "?")
	if p == "" || wasm.LiveTVSyncPath(p) {
		return true
	}
	return p == "/ether/test" || p == "/ether/event" ||
		strings.HasPrefix(p, "/ether/v1/live/") ||
		strings.HasPrefix(p, "/ether/job/") ||
		strings.HasPrefix(p, "/ether/action/") ||
		strings.HasPrefix(p, "/ether/v1/flow-actions/")
}

func (h *host) LiveTVSources(ctx context.Context) ([]GrantedLiveTVSource, error) {
	if !liveTVSourcesAllowedPath(callPathFromContext(ctx)) {
		return nil, fmt.Errorf("%w: livetv.sources is not allowed on this route", ErrPermissionDenied)
	}
	r, g, err := h.record(ctx)
	if err != nil {
		return nil, err
	}
	level := ""
	if r.Manifest.Ether != nil {
		level = normLevel(r.Manifest.Ether.Permissions.LiveTV)
	}
	if err := h.deny(ctx, r, g, "livetv", level, func(l string) bool { return l == "read" }); err != nil {
		return nil, err
	}
	ids := normalizeGrantIDs(g.LiveTVSources)
	if len(ids) == 0 {
		return []GrantedLiveTVSource{}, nil
	}
	excludedIDs := make([]string, 0, len(g.LiveTVExcludedSources))
	for _, id := range ids {
		if g.liveTVExcludedGranted(id) {
			excludedIDs = append(excludedIDs, id)
		}
	}
	backend := h.m.deps.Backends.LiveTVSources
	if backend == nil {
		return nil, ErrUnavailable
	}
	sources, err := backend(ctx, ids, excludedIDs, g.liveTVIncludeAdult())
	if err != nil {
		return nil, err
	}
	allowed := make(map[string]bool, len(ids))
	for _, id := range ids {
		allowed[id] = true
	}
	out := make([]GrantedLiveTVSource, 0, len(sources))
	for _, src := range sources {
		if !allowed[strings.TrimSpace(src.ID)] {
			continue
		}
		out = append(out, src)
	}
	return out, nil
}

func (h *host) LiveTVChannels(ctx context.Context, sourceID string, opts LiveTVChannelsOptions) (LiveTVChannelsPage, error) {
	if !liveTVChannelsAllowedPath(callPathFromContext(ctx)) {
		return LiveTVChannelsPage{}, fmt.Errorf("%w: livetv.channels is not allowed on this route", ErrPermissionDenied)
	}
	r, g, err := h.record(ctx)
	if err != nil {
		return LiveTVChannelsPage{}, err
	}
	level := ""
	if r.Manifest.Ether != nil {
		level = normLevel(r.Manifest.Ether.Permissions.LiveTV)
	}
	if err := h.deny(ctx, r, g, "livetv", level, func(l string) bool { return l == "read" }); err != nil {
		return LiveTVChannelsPage{}, err
	}
	sourceID = strings.TrimSpace(sourceID)
	if sourceID == "" || !g.liveTVSourceGranted(sourceID) {
		h.noteDenied(ctx, "livetv")
		return LiveTVChannelsPage{}, fmt.Errorf("%w: IPTV source was not granted to this plugin", ErrPermissionDenied)
	}
	includeExcluded := g.liveTVExcludedGranted(sourceID)
	if !includeExcluded {
		opts.IncludeExcluded = false
	}
	backend := h.m.deps.Backends.LiveTVChannels
	if backend == nil {
		return LiveTVChannelsPage{}, ErrUnavailable
	}
	page, err := backend(ctx, sourceID, g.liveTVIncludeAdult(), includeExcluded, opts)
	if err != nil {
		return LiveTVChannelsPage{}, err
	}
	out := make([]GrantedLiveTVChannel, 0, len(page.Channels))
	for _, ch := range page.Channels {
		if strings.TrimSpace(ch.SourceID) != sourceID || !strings.HasPrefix(ch.StreamRef, liveTVRefPrefix) {
			continue
		}
		ch.Logo = sanitizeLiveTVLogoURL(ch.Logo)
		out = append(out, ch)
	}
	return LiveTVChannelsPage{
		Channels:   out,
		NextCursor: page.NextCursor,
		Truncated:  page.Truncated,
	}, nil
}

var sensitiveLogoQueryTokens = []string{
	"password", "passwd", "pass", "pwd", "token", "auth", "apikey", "api_key", "key", "secret", "username", "user",
}

// sanitizeLiveTVLogoURL keeps only credential-free http(s) logo URLs, dropping
// userinfo and common credential/token query parameters so provider secrets
// never leak through channel artwork URLs.
func sanitizeLiveTVLogoURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	u.User = nil
	if u.RawQuery != "" {
		q := u.Query()
		changed := false
		for k := range q {
			lower := strings.ToLower(k)
			for _, tok := range sensitiveLogoQueryTokens {
				if lower == tok || strings.Contains(lower, tok) {
					q.Del(k)
					changed = true
					break
				}
			}
		}
		if changed {
			u.RawQuery = q.Encode()
		}
	}
	return u.String()
}
