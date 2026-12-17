package catalog

import (
	"context"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

type visibilityEvidenceKey struct{}

type titleVisibilityEvidence struct {
	detailChecked, detailed         bool
	ownedChecked, owned             bool
	releaseChecked, observedRelease bool
}

type visibilityEvidenceBatch struct {
	catalog  *Catalog
	viewer   *core.User
	byKey    map[core.RatingKey]titleVisibilityEvidence
	complete bool
}

func (c *Catalog) visibilityEvidence(ctx context.Context, key core.RatingKey) (titleVisibilityEvidence, bool) {
	batch, _ := ctx.Value(visibilityEvidenceKey{}).(visibilityEvidenceBatch)
	fact, ok := batch.byKey[key]
	return fact, ok && batch.catalog == c
}

// PrepareVisibilityEvidence reads the stored facts used by point policy
// checks for these candidates and their parents. The policy still evaluates
// each title's supplied metadata, including its rating and inherited rules.
func (c *Catalog) PrepareVisibilityEvidence(ctx context.Context, viewer *core.User, titles []core.Title) context.Context {
	id := core.CatalogViewerID(core.WithCatalogViewer(ctx, viewer))
	strict := c.strictViewer(id, userRestricted(viewer))
	digital := c.config().ReleaseMode == config.ModeDigital
	policy := c.viewerFilter(id, true)
	arr, _ := policy.ForArrLibrary()
	owned := digital || arr != policy
	if len(titles) == 0 || !strict && !owned {
		return ctx
	}

	previous, _ := ctx.Value(visibilityEvidenceKey{}).(visibilityEvidenceBatch)
	if previous.catalog != c || previous.viewer != viewer || !previous.complete {
		previous = visibilityEvidenceBatch{}
	}
	facts := make(map[core.RatingKey]titleVisibilityEvidence, len(titles))
	keys := make([]core.RatingKey, 0, len(titles))
	for _, title := range titles {
		for _, key := range [...]core.RatingKey{title.Key, title.ShowKey} {
			prior := previous.byKey[key]
			covered := prior.detailChecked == strict && prior.ownedChecked == owned && prior.releaseChecked == digital
			if _, exists := facts[key]; key != 0 && !exists && !covered {
				facts[key] = titleVisibilityEvidence{detailChecked: strict, ownedChecked: owned, releaseChecked: digital}
				keys = append(keys, key)
			}
		}
	}
	if len(keys) == 0 {
		return ctx
	}

	detailSQL, releaseSQL, ownedSQL := "1=0", "1=0", "1=0"
	if strict {
		detailSQL = "t.detail<>0"
	}
	if digital {
		releaseSQL = observedHomeReleaseSQL("t.key")
	}
	var scopeArgs []any
	if owned {
		var scope string
		scope, scopeArgs = ownedViewerLibraryScope(viewer)
		ownedSQL = "(t.adult=0 AND (EXISTS " + c.arrDownloadMatchSQL(scope) +
			" OR EXISTS " + localLibraryMatchSQL(scope) + "))"
	}
	filter, keyArgs := c.keyMembership("t.key", false, keys)
	args := make([]any, 0, 2*len(scopeArgs)+len(keyArgs))
	args = append(args, scopeArgs...)
	args = append(args, scopeArgs...)
	args = append(args, keyArgs...)
	err := func() error {
		rows, err := c.db.QueryContext(ctx, "SELECT t.key,"+detailSQL+","+ownedSQL+","+releaseSQL+
			" FROM catalog_titles t WHERE "+filter, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var key core.RatingKey
			fact := titleVisibilityEvidence{detailChecked: strict, ownedChecked: owned, releaseChecked: digital}
			if err := rows.Scan(&key, &fact.detailed, &fact.owned, &fact.observedRelease); err != nil {
				return err
			}
			facts[key] = fact
		}
		return rows.Err()
	}()
	if err != nil {
		for _, key := range keys {
			facts[key] = titleVisibilityEvidence{detailChecked: strict, ownedChecked: owned, releaseChecked: digital}
		}
	}
	for key, fact := range previous.byKey {
		if _, checked := facts[key]; !checked {
			facts[key] = fact
		}
	}
	return context.WithValue(ctx, visibilityEvidenceKey{}, visibilityEvidenceBatch{catalog: c, viewer: viewer, byKey: facts, complete: err == nil})
}
