package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/viewerpolicy"
)

// keptSearchTotals holds the exact totals of the last searches. For a viewer with
// limits a common word's total looks at every title that has the word. An app asks for
// it with each page it scrolls to, and again when the same word is typed.
//
// A total holds as long as a list's does (cachedCount): until a title is written, for a
// minute at most, and for the rules it was counted with. Labels can come from an owner's
// tag or collection, which the catalogue's stamp doesn't tell of, so a total also carries
// the generation of what viewers' rules read.
type keptSearchTotals struct {
	mu sync.Mutex
	m  map[[sha256.Size]byte]keptSearchTotal
}

const maxKeptSearchTotals = 512

type keptSearchTotal struct {
	gen           uint64
	minute, rules int64
	total, exact  int
	named         bool
}

// searchTotalSlot is where the total of one search is kept.
type searchTotalSlot struct {
	key  [sha256.Size]byte
	want keptSearchTotal // the stamps it has now
}

// searchTotalSlot names a search by all that is counted: the lists of hits with their bound
// values, as they are written into the question, and the rules. Two searches for the same
// word can count different lists. ok is false when its total can't be kept.
func (c *Catalog) searchTotalSlot(ctx context.Context, query, policy string, counted []storedLexemeRankSource, filters []core.Filter) (slot searchTotalSlot, ok bool) {
	rules, err := viewerpolicy.Read(ctx, c.metadataReader(ctx))
	if err != nil || rules <= 0 {
		return slot, false
	}
	slot.want = keptSearchTotal{gen: c.writeGen.Load(), minute: c.minuteBucket(), rules: rules}
	hash := sha256.New()
	part := func(text string) {
		var size [8]byte
		binary.LittleEndian.PutUint64(size[:], uint64(len(text)))
		hash.Write(size[:])
		hash.Write([]byte(text))
	}
	part(query)
	for _, source := range counted {
		part(source.sql)
		for _, arg := range source.args {
			part(fmt.Sprintf("%T %v", arg, arg))
		}
	}
	// The rules about a season name the second they were written in. How long a
	// total holds is the minute's business (want).
	now := c.now().Unix()
	for _, second := range []int64{now, now - 1} {
		policy = strings.ReplaceAll(policy, "="+strconv.FormatInt(second, 10), "=now")
	}
	part(policy)
	part(responseexpiry.Partition(ctx))
	part(strconv.FormatBool(core.CatalogViewerRestricted(ctx)))
	for _, f := range filters {
		f = c.viewerPaging(ctx, f)
		if filterHasViewerState(f) || f.CollectionMembers != 0 {
			return slot, false
		}
		evidence, err := c.browseEvidenceRevision(ctx, f, c.now().Unix())
		if err != nil {
			return slot, false
		}
		part(c.browseAvailabilityPolicyKey(f))
		part(browseFilterKey(c.policyKeyFilter(f)))
		part(evidence)
	}
	hash.Sum(slot.key[:0])
	return slot, true
}

func (c *Catalog) keptSearchTotal(slot searchTotalSlot) (keptSearchTotal, bool) {
	c.searchTotals.mu.Lock()
	defer c.searchTotals.mu.Unlock()
	kept, ok := c.searchTotals.m[slot.key]
	return kept, ok && kept.gen == slot.want.gen && kept.minute == slot.want.minute && kept.rules == slot.want.rules
}

// keepSearchTotal keeps a total just counted, unless something was written meanwhile.
func (c *Catalog) keepSearchTotal(ctx context.Context, slot searchTotalSlot, counted keptSearchTotal) {
	if rules, err := viewerpolicy.Read(ctx, c.metadataReader(ctx)); err != nil || rules != slot.want.rules || c.writeGen.Load() != slot.want.gen {
		return
	}
	kept := slot.want
	kept.total, kept.exact, kept.named = counted.total, counted.exact, counted.named
	c.searchTotals.mu.Lock()
	defer c.searchTotals.mu.Unlock()
	if c.searchTotals.m == nil || len(c.searchTotals.m) >= maxKeptSearchTotals {
		c.searchTotals.m = map[[sha256.Size]byte]keptSearchTotal{}
	}
	c.searchTotals.m[slot.key] = kept
}
