package catalog

import (
	"context"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A document frequency answers the total when the full kind is in scope
// and its dates and aliases cannot remove a posting. Owner status alone
// does not establish that: owners can search a custom library or apply
// the release gate and the same request filters as another viewer.
func (c *Catalog) canUseStoredFrequency(ctx context.Context, filters []core.Filter) ([]core.MediaType, bool, error) {
	if core.CatalogViewerRestricted(ctx) || len(filters) == 0 {
		return nil, false, nil
	}
	cfg, now := c.config(), c.now().Unix()
	release, _ := c.searchRootReleaseSQL("t")
	release = c.orPlaybackPin("t", release)
	var types []core.MediaType
	for _, f := range filters {
		if f.Type != core.TypeMovie && f.Type != core.TypeShow && f.Type != core.TypeSeason && f.Type != core.TypeEpisode {
			return nil, false, nil
		}
		types = append(types, f.Type)
		if f.Type == core.TypeEpisode || f.Type == core.TypeSeason {
			// A zero frequency for this kind needs no admission proof.
			// The caller checks it before using the root shortcut.
			continue
		}
		f = c.viewerPaging(ctx, f)
		f.SearchVisibility = true
		if !f.CatalogCandidates {
			if policy := c.libraryViewerPolicy(f, f.CatalogViewerID, true); !policy.Passive() {
				return nil, false, nil
			}
			// Leave the proven pass-through rule out of the predicate
			// comparison below. The actual page still compiles it.
			f.CatalogCandidates = true
		}
		conditions, _, err := c.browseConditions(f, false, browseAllTiers, cfg, now, false, true, nil)
		if err != nil {
			return nil, false, err
		}
		if slices.ContainsFunc(conditions, func(condition string) bool {
			switch condition {
			case "t.adult=0", "t.type=?", "1=1", release:
				return false
			default:
				return true
			}
		}) {
			return nil, false, nil
		}
	}
	return types, true, nil
}

type storedFrequencyCount struct {
	coverage string
	extras   []storedPostingArm
	live     map[core.RatingKey]core.TitleNameRank
}

// readStoredFrequencyTotal uses a bounded set of frequency, scope and live
// key probes. Optional sources can still add exact counts of results outside
// the counted coverage.
func (c *Catalog) readStoredFrequencyTotal(ctx context.Context, arms []storedPostingArm, live []rootSearchRank,
	filters []core.Filter, page *core.CanonicalSearchPage) (storedFrequencyCount, error) {
	var coverage string
	var extras []string
	var extraArms []storedPostingArm
	for _, arm := range arms {
		if arm.coverage {
			coverage = arm.gram
		} else {
			extras = append(extras, arm.gram)
			extraArms = append(extraArms, arm)
		}
	}
	if coverage == "" {
		return storedFrequencyCount{}, nil
	}
	kinds, safe, err := c.canUseStoredFrequency(ctx, filters)
	if err != nil || !safe {
		return storedFrequencyCount{}, err
	}

	exact, near, prefix := "n:"+coverage[2:], "a:"+coverage[2:], "h:"+coverage[2:]
	movie, show := slices.Contains(kinds, core.TypeMovie), slices.Contains(kinds, core.TypeShow)
	season, episode := slices.Contains(kinds, core.TypeSeason), slices.Contains(kinds, core.TypeEpisode)
	var counts, roots []string
	for _, entry := range []struct {
		inScope bool
		column  string
		kind    string
	}{
		{movie, "movies", "movie"}, {show, "shows", "show"}, {season, "seasons", ""}, {episode, "episodes", ""},
	} {
		if entry.inScope {
			counts = append(counts, entry.column)
			if entry.kind != "" {
				roots = append(roots, "'"+entry.kind+"'")
			}
		}
	}
	quantity := strings.Join(counts, "+")
	extra := "FALSE"
	var extraArgs []any
	if len(extras) > 0 {
		extra = "EXISTS(SELECT 1 FROM catalog_search_frequency WHERE gram IN (" + placeholders(len(extras)) + ") AND documents>0)"
		for _, gram := range extras {
			extraArgs = append(extraArgs, gram)
		}
	}
	// One point query for each frequency and at most two date range
	// probes per root kind. A single excluded row invalidates the shortcut.
	unsafe := []string{"EXISTS(SELECT 1 FROM catalog_identity_alias)"}
	var args []any
	frequency := func(gram string) string {
		args = append(args, gram)
		return "COALESCE((SELECT " + quantity + " FROM catalog_search_frequency WHERE gram=?),0)"
	}
	totalSQL, exactSQL := frequency(coverage), frequency(exact)
	namedSQL := "(" + frequency(near) + "+" + frequency(prefix) + ">0)"
	args = append(args, extraArgs...)
	if season || episode {
		var children []string
		if season {
			children = append(children, "seasons")
		}
		if episode {
			children = append(children, "episodes")
		}
		unsafe = append(unsafe, "EXISTS(SELECT 1 FROM catalog_search_frequency WHERE gram=? AND "+strings.Join(children, "+")+">0)")
		args = append(args, coverage)
	}
	for _, kind := range roots {
		base := "SELECT 1 FROM catalog_titles WHERE type=" + kind + " AND adult=0 AND "
		unsafe = append(unsafe, "EXISTS("+base+"release_known=0)")
		if kind != "'movie'" || !c.config().ShowUpcomingMovies {
			unsafe = append(unsafe, "EXISTS("+base+"release_known=1 AND released_ts>?)")
			args = append(args, c.now().Unix())
		}
	}
	query := "SELECT " + totalSQL + "," + exactSQL + "," + namedSQL + "," + extra + ",(" + strings.Join(unsafe, " OR ") + ")"
	var total, exactTotal int
	var hasNamed, uncovered, hasExtras bool
	if err := c.metadataReader(ctx).QueryRowContext(ctx, query, args...).Scan(&total, &exactTotal, &hasNamed, &hasExtras, &uncovered); err != nil {
		return storedFrequencyCount{}, err
	}
	if uncovered {
		return storedFrequencyCount{}, nil
	}
	page.Total, page.ExactTitlePrefix = total, exactTotal
	page.Named = hasNamed || exactTotal > 0
	result := storedFrequencyCount{coverage: coverage}
	if hasExtras {
		result.extras = extraArms
	}
	if len(live) == 0 {
		return result, nil
	}

	keys := make([]core.RatingKey, len(live))
	for i, row := range live {
		keys[i] = row.key
	}
	in, bind := c.keyMembership("p.key", false, keys)
	typed := strings.Join(roots, ",")
	if typed == "" {
		return result, nil
	}
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), "SELECT p.key,CASE WHEN "+
		postingExists("?", "p.key")+" THEN 2 ELSE 0 END FROM catalog_search_postings p WHERE p.gram=? AND p.kind IN ("+
		typed+") AND "+in, append([]any{exact, coverage}, bind...)...)
	if err != nil {
		return storedFrequencyCount{}, err
	}
	defer rows.Close()
	result.live = make(map[core.RatingKey]core.TitleNameRank, len(live))
	for rows.Next() {
		var key core.RatingKey
		var rank core.TitleNameRank
		if err := rows.Scan(&key, &rank); err != nil {
			return storedFrequencyCount{}, err
		}
		result.live[key] = rank
	}
	return result, rows.Err()
}
