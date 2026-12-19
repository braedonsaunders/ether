package catalog

import (
	"context"
	"database/sql"
	"errors"
	"strconv"

	"github.com/braedonsaunders/ether/internal/core"
)

type metadataDefaultLoader func(context.Context, *core.Title) (core.MetadataSourceID, error)

func (c *Catalog) SetMetadataSourceDefault(load func(context.Context, *core.Title) (core.MetadataSourceID, error)) {
	if load == nil {
		c.metadataSourceDefault.Store(nil)
		return
	}
	fn := metadataDefaultLoader(load)
	c.metadataSourceDefault.Store(&fn)
}

func (c *Catalog) titleDetailsSource(ctx context.Context, t *core.Title) (core.MetadataSourceID, error) {
	if load := c.metadataSourceDefault.Load(); load != nil && ctx.Value(resolvingEpisodeDefault{}) == nil {
		src, err := (*load)(context.WithValue(ctx, resolvingEpisodeDefault{}, true), t)
		if err != nil || src != "" {
			return src, err
		}
	}
	var source core.MetadataSourceID
	err := c.db.QueryRowContext(ctx, `SELECT provider FROM catalog_title_detail_source WHERE key=?`, t.Key).Scan(&source)
	if err == nil {
		return source, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if t.IDs.TMDB > 0 {
		return core.MetadataTMDB, nil
	}
	if t.IDs.TVDB > 0 {
		return core.MetadataTVDB, nil
	}
	return "", nil
}

// TitleSourceRef resolves title's reference in source's namespace, consulting
// stored identities before falling back to FindByExternal.
func (c *Catalog) TitleSourceRef(ctx context.Context, title *core.Title, source core.MetadataSource) (core.ProviderRef, error) {
	if title == nil || source == nil {
		return core.ProviderRef{}, core.ErrNotFound
	}
	return c.titleSourceRef(ctx, title, source)
}

func (c *Catalog) titleSourceRef(ctx context.Context, title *core.Title, source core.MetadataSource) (core.ProviderRef, error) {
	if title.Type == core.TypeShow {
		return c.providerShow(ctx, title, source)
	}
	ref := core.ProviderRef{Source: source.ID(), Type: title.Type}
	switch source.ID() {
	case core.MetadataTMDB:
		if title.IDs.TMDB > 0 {
			ref.ID = strconv.FormatInt(title.IDs.TMDB, 10)
		}
	case core.MetadataTVDB:
		if title.IDs.TVDB > 0 {
			ref.ID = strconv.FormatInt(title.IDs.TVDB, 10)
		}
	}
	if ref.ID != "" {
		return ref, nil
	}
	err := c.db.QueryRowContext(ctx, `SELECT provider_id FROM catalog_identity WHERE key=? AND provider=? AND kind=? ORDER BY seq LIMIT 1`, title.Key, source.ID(), title.Key.Kind()).Scan(&ref.ID)
	if err == nil {
		return ref, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return ref, err
	}
	refs, err := source.FindByExternal(ctx, title.IDs, title.Type)
	if err != nil {
		return ref, err
	}
	if len(refs) != 1 || refs[0].Source != source.ID() || refs[0].Type != title.Type || refs[0].ID == "" {
		return ref, core.ErrNotFound
	}
	return refs[0], nil
}

// sourceTitleDetails serves the cached title for an unavailable provider. The
// explicit refresh path instead reports that it cannot load fresh details.
func (c *Catalog) sourceTitleDetails(ctx context.Context, t *core.Title, source core.MetadataSourceID, force bool) (*core.Title, error) {
	if !force {
		return t, nil
	}
	src := c.metadataSources.Get(source)
	if src == nil || !src.Configured() {
		return nil, core.ErrUnsupported
	}
	ref, err := c.titleSourceRef(ctx, t, src)
	if err != nil {
		return nil, err
	}
	return c.fetchSourceTitleDetails(ctx, t, src, ref, force)
}

func (c *Catalog) fetchSourceTitleDetails(ctx context.Context, t *core.Title, src core.MetadataSource, ref core.ProviderRef, force bool) (*core.Title, error) {
	fresh, err := src.Lookup(ctx, ref)
	if err != nil {
		if !force {
			return t, nil
		}
		return nil, err
	}
	if fresh == nil || fresh.Adult || fresh.Type != t.Type {
		if !force {
			return t, nil
		}
		return nil, core.ErrNotFound
	}
	fresh.IDs, err = sourceReferenceIDs(ref, fresh.IDs)
	if err != nil || !matchIdentity(t.IDs, fresh.IDs).compatible() {
		if !force {
			return t, nil
		}
		return nil, core.ErrMetadataIdentity
	}
	if src.ID() == core.MetadataPlex {
		// A claim-derived payload must never be merged into the public
		// catalogue row, which outlives the connected account.
		return t, nil
	}
	fresh.Key, fresh.IDs = t.Key, mergeSourceIDs(fresh.IDs, t.IDs)
	if err := c.reconcileTitleIdentity(ctx, fresh); err != nil {
		return nil, err
	}
	if err := c.storeSourceDetails(ctx, fresh, src.ID(), true); err != nil {
		return nil, err
	}
	return c.storedTitle(ctx, fresh.Key)
}

// refreshPlexShowDetails updates the claim-scoped root without selecting Plex
// for episode order or writing its payload to the shared title.
func (c *Catalog) refreshPlexShowDetails(ctx context.Context, show *core.Title) error {
	src := c.metadataSources.Get(core.MetadataPlex)
	ctx = c.bindOrderAccount(core.WithMetadataRefresh(ctx), src)
	if err := c.checkOrderAccount(ctx, core.MetadataPlex); err != nil {
		return err
	}
	ref, err := c.resolveProviderShow(ctx, show, src, false)
	if err != nil {
		return err
	}
	fresh, err := src.Lookup(ctx, ref)
	if err != nil {
		return err
	}
	if fresh == nil || fresh.Adult || fresh.Type != core.TypeShow || !matchIdentity(show.IDs, fresh.IDs).compatible() {
		return core.ErrMetadataIdentity
	}
	release, err := c.acquireOrderPublication(ctx, core.MetadataPlex)
	if err != nil {
		return err
	}
	defer release()
	tx, err := c.beginOrderWrite(ctx, show.Key)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ctx = context.WithValue(ctx, plexShowPublicationKey{}, fresh)
	ctx = context.WithValue(ctx, publishedShowRefKey{}, ref)
	return c.finishOrderPublication(ctx, tx, show.Key, core.EpisodeOrder{Source: core.MetadataPlex})
}
