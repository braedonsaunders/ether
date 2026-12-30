package newznab

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/vault"
)

type vaultLookupKey struct{}
type vaultRepairKey struct{}

// WithVaultLookup lets a missing file use a previous search's download
// descriptor. Ordinary vault hits do not need to read the search results.
func WithVaultLookup(ctx context.Context, lookup func(context.Context, vault.Entry) []core.Release) context.Context {
	return context.WithValue(ctx, vaultLookupKey{}, lookup)
}

func (m *Manager) recoverVaultNZB(ctx context.Context, key vault.Key) ([]byte, error) {
	if !core.AttendedPlay(ctx) || core.IsSpeculative(ctx) || core.KeepWork(ctx) || core.LocalResponse(ctx) ||
		core.IsPlaybackProbe(ctx) || core.WarmingUsesKnownSources(ctx) || !strings.HasPrefix(string(key), nzb.ContentIDPrefix) {
		return nil, vault.ErrPayloadMissing
	}
	e, err := m.opts.Vault.Entry(ctx, key)
	if err != nil {
		return nil, err
	}
	if e.Kind != vault.KindUsenet || e.Health == vault.HealthDead {
		return nil, core.ErrNotAvailable
	}
	origin, err := m.vaultOrigin(ctx, e)
	if err != nil {
		return nil, err // a failed search tells us nothing about the release
	}
	if origin.ID != "" {
		// Re-enter ordinary acquisition with the indexer release. This also
		// joins a concurrent grab and honours removals, refusals and quotas.
		body, err := m.FetchNZB(context.WithValue(ctx, vaultRepairKey{}, key), origin)
		if err == nil {
			// The result can also come from a flight somebody else started.
			err = checkVaultContent(body, key)
		}
		if err == nil {
			return body, nil
		}
		if !vaultReleaseGone(err) {
			return nil, err
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	// Another Play may have put the file back while the search ran.
	retired, writeErr := vault.RetireMissing(ctx, m.opts.Vault, e)
	if writeErr != nil {
		m.log.WarnContext(ctx, "vault: could not retire missing file", "err", writeErr)
	} else if !retired {
		if rec, err := m.opts.Vault.Get(ctx, key); err == nil {
			return m.vaultNZB(ctx, key, rec)
		}
	}
	return nil, core.ErrNotAvailable
}

func checkVaultContent(body []byte, key vault.Key) error {
	switch nzb.ContentID(body) {
	case "":
		return ErrNotNZB
	case string(key):
		return nil
	default:
		return core.ErrWrongContent
	}
}

// An account limit, refusal or an unreachable server can clear on the next
// Play. Only a definitive answer about the requested file retires the row.
func vaultReleaseGone(err error) bool {
	if errors.Is(err, core.ErrWrongContent) || errors.Is(err, core.ErrCopyGone) || errors.Is(err, core.ErrNotMediaFile) {
		return true
	}
	var api *APIError
	return errors.As(err, &api) && !api.Budget && core.SourceRetryAt(err).IsZero() &&
		(api.HTTPStatus == http.StatusNotFound || api.HTTPStatus == http.StatusGone || api.DocumentCode == 300)
}

// An empty release with no error means a completed search found no match.
func (m *Manager) vaultOrigin(ctx context.Context, e vault.Entry) (core.Release, error) {
	sources, anime, scoped := core.FetchSources(ctx)
	if !scoped || e.Source == "" || e.Source == vault.IndexerID {
		return core.Release{}, core.ErrSourceUnavailable
	}
	cl, err := m.releaseClient(core.Release{IndexerID: e.Source})
	if err != nil {
		return core.Release{}, core.ErrSourceUnavailable
	}
	req := core.SearchRequest{Sources: sources, Anime: anime, Type: core.TypeMovie, Title: e.Name, ManualQuery: e.Name, UsenetOnly: true}
	if e.Season > 0 || e.Episode > 0 {
		req.Type = core.TypeEpisode
	}
	// A mixed source can be allowed to list torrents but not NZBs.
	cfg := cl.Config()
	source := sourceOf(cfg, e.Source)
	source.Protocol = core.ProtocolUsenet
	if indexerRequestSkipReason(ctx, req, cfg, e.Source) != "" || !sources.MayServe(source) {
		return core.Release{}, core.ErrSourceUnavailable
	}
	match := func(rows []core.Release) (core.Release, error) {
		for _, r := range rows {
			if r.IndexerID != e.Source || r.Protocol != core.ProtocolUsenet || r.ID == "" {
				continue
			}
			// Older rows can lack the original release ID. A name alone
			// never authorizes a download, even on the same account.
			if r.ID != e.CacheID && nzbFlightKey(r) != e.CacheID && r.Name != e.Name {
				continue
			}
			key, err := m.StoredNZB(ctx, r)
			if err != nil {
				return core.Release{}, err
			}
			if key == e.Key {
				return r, nil
			}
		}
		return core.Release{}, nil
	}
	if lookup, ok := ctx.Value(vaultLookupKey{}).(func(context.Context, vault.Entry) []core.Release); ok {
		if r, err := match(lookup(ctx, e)); err != nil || r.ID != "" {
			return r, err
		}
	}
	if e.Name == "" || credentialLike.MatchString(e.Name) || core.CachedIndexerSearch(ctx) {
		return core.Release{}, core.ErrSourceUnavailable
	}
	searchCtx, coverage := core.WithSearchCoverage(context.WithValue(ctx, vaultRepairKey{}, e.Key))
	rows, err := cl.Search(searchCtx, req)
	if err != nil {
		return core.Release{}, err
	}
	r, err := match(rows)
	if err == nil && r.ID == "" && coverage.Incomplete() {
		return core.Release{}, core.ErrSourceUnavailable
	}
	return r, err
}

func (m *Manager) vaultNZB(ctx context.Context, key vault.Key, rec *vault.Record) ([]byte, error) {
	if rec.Kind != vault.KindUsenet || len(rec.XML) == 0 {
		return nil, vault.ErrPayloadMissing
	}
	if rec.NZB.HasExecutablePayload() {
		return nil, core.ErrNotMediaFile
	}
	touchVaultForRead(ctx, m.opts.Vault, key)
	return rec.XML, nil
}
