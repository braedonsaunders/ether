package pluginitems

import (
	"context"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/reqmemo"
)

// A numeric range filter has no posting seek on the admission indexes:
// shelf admission stopped writing range-prefix postings because rebuilding
// them wrote tens of gigabytes. Walking the ordered admission band and
// probing the range on every row reads band/matches rows per page, so a
// narrow range (or one whose holders sort late, like undated titles) reads
// most of the library. When the range holds at most this many postings, a
// shelf arm leads from them instead: it reads at most this many postings
// and sorts them, the same shape a viewer-led arm already uses.
//
// Above the ceiling the band walk is kept. It then expects at most
// band/shelfRangePostingCeiling rows per returned title.
const shelfRangePostingCeiling = 4096

// clauseRangePostingProbe lists the clause's plugin_item_fields postings
// through the same partial range indexes the driver reads, without DISTINCT,
// so both engines stop at the LIMIT instead of hashing every match first.
// A posting count is never lower than the distinct item count.
func clauseRangePostingProbe(c browseFacetClause) (string, []any) {
	if len(c.disjuncts) == 0 {
		return "", nil
	}
	arms := make([]string, 0, len(c.disjuncts))
	var args []any
	for _, d := range c.disjuncts {
		pred := d.partialPred
		if pred == "" {
			pred = c.defaultPart
		}
		arms = append(arms, "SELECT 1 AS hit FROM plugin_item_fields f WHERE f.field = ? AND "+pred+" AND "+d.sql)
		args = append(args, c.key)
		args = append(args, d.args...)
	}
	return "SELECT COUNT(*) FROM (" + strings.Join(arms, " UNION ALL ") + " LIMIT ?) postings", args
}

// shelfRangePostingsNarrow reports whether the driver's range holds at most
// shelfRangePostingCeiling postings. The probe reads at most ceiling+1 index
// entries, once per request for each distinct range.
func (s *Service) shelfRangePostingsNarrow(ctx context.Context, driver *browseDriver) (bool, error) {
	key := fmt.Sprintf("plugin-shelf-range-postings:%p:%s:%v", s, driver.rangeProbe, driver.rangeProbeArgs)
	return reqmemo.Do(ctx, key, func() (bool, error) {
		var n int
		args := append(append([]any(nil), driver.rangeProbeArgs...), shelfRangePostingCeiling+1)
		if err := s.catalogueReader(ctx).QueryRowContext(ctx, driver.rangeProbe, args...).Scan(&n); err != nil {
			return false, err
		}
		return n <= shelfRangePostingCeiling, nil
	})
}
