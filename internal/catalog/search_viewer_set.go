package catalog

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/searchfile"
	"github.com/braedonsaunders/ether/internal/store"
)

// Which of the titles found a viewer may see, the database says, by the rules of
// the page. Asked by key that takes seconds where a word has half a million
// titles, and at every key that is pressed. So:
//
//   - A viewer without limits sees every dated film and show but the exceptions
//     (searchExceptions), a few thousand titles.
//   - Else, for a common word, every title is judged once, in key order, which
//     takes a fraction for each. The answer does not depend on the word, so it
//     serves the next words too. Seasons and episodes are put together by their
//     series, which is judged once for all of the same facts.

// viewerSets holds the answers for every title.
type viewerSets struct {
	mu      sync.Mutex
	sets    map[string]*viewerSet     // by policy
	reading map[string]*viewerReading // by policy: one at a time
	begun   int                       // readings, for tests
}

type viewerSet struct {
	snapshot *searchfile.Snapshot
	titles   titleSet
	state    string    // of everything else that decides (viewerState)
	read     time.Time // when the reading began
	ended    time.Time
	used     time.Time
}

// serves reports whether the set may still answer for a total. Titles that
// changed since it was read are judged again in any case.
func (s *viewerSet) serves(state string) bool {
	return s.state == state || time.Since(s.ended) < max(viewerSetServes, 5*s.ended.Sub(s.read))
}

type viewerReading struct {
	done  chan struct{}
	set   *viewerSet
	err   error
	asked atomic.Int64 // when somebody last asked for it
	wait  atomic.Int32 // how many wait for it
}

const (
	// viewerSetsHeld is how many answers are kept, each a bit for every title.
	viewerSetsHeld = 32
	// viewerSetReaders read the titles side by side.
	viewerSetReaders = 4
	// viewerSetWait is how long a page waits for its exact total. After that it
	// says that there are more, and a later page or search has the number.
	viewerSetWait = 700 * time.Millisecond
	// A reading ends when nobody has asked for it this long.
	viewerSetWanted = time.Minute
	// While titles are written, an answer serves this long after it was ready,
	// longer where the reading took long, with the titles that changed judged
	// again.
	viewerSetServes = 10 * time.Second
)

// searchJudgeLimits say how the database is asked which titles a viewer may see.
// The answers are the same. Zero is the usual limit; only tests set another.
type searchJudgeLimits struct {
	// Up to oneByOne titles are asked by key, more by reading every title.
	oneByOne int
	// noExceptions asks about every title, also for a viewer without limits.
	noExceptions bool
}

func (l searchJudgeLimits) keyed() int { return cmp.Or(l.oneByOne, 4000) }

// askedWithoutExceptions is how many titles are cheaper to ask about than the
// exceptions are to read.
const askedWithoutExceptions = 50

// errTotalLater: the total is still being counted.
var errTotalLater = errors.New("the total of this search is still being counted")

// seen returns which of hits the viewer may see. wait bounds how long the caller
// waits for a reading of all titles (0: as long as it can).
func (a *admission) seen(ctx context.Context, hits []titleHit, wait time.Duration) (titleSet, error) {
	if len(hits) > askedWithoutExceptions {
		if err := a.tell(ctx); err != nil {
			return nil, err
		}
	}
	seen := newTitleSet(a.m.snapshot.Len())
	for _, kinds := range []searchfile.Kind{rootKinds, childKinds} {
		var ords []uint32
		for _, hit := range hits {
			if a.m.snapshot.Kind(hit.ord)&kinds != 0 && !a.out(hit.ord) {
				ords = append(ords, hit.ord)
			}
		}
		if len(ords) <= a.c.searchJudge.keyed() || kinds == rootKinds && a.plain != 0 {
			if err := a.ask(ctx, ords, seen.add); err != nil {
				return nil, err
			}
			continue
		}
		all, err := a.c.viewerTitles(ctx, a.m, kinds, filtersOf(a.filters, kinds), wait)
		if err != nil {
			return nil, err
		}
		for _, ord := range ords {
			if all.has(ord) {
				seen.add(ord)
			}
		}
	}
	return seen, nil
}

// aMoment finds what may be the clock in a policy.
var aMoment = regexp.MustCompile(`\b[12][0-9]{9}\b`)

// policyKey names a policy: its text and values, with the clock left out. It
// names the viewer where the policy does.
func (c *Catalog) policyKey(ctx context.Context, kinds searchfile.Kind, policy string, policyArgs []any) (string, error) {
	raw, err := json.Marshal(policyArgs)
	if err != nil {
		return "", err
	}
	now := c.now().Unix()
	text := aMoment.ReplaceAllStringFunc(policy+"\x00"+string(raw), func(moment string) string {
		if at, err := strconv.ParseInt(moment, 10, 64); err == nil && at > now-60 && at <= now {
			return "now"
		}
		return moment
	})
	sum := sha256.Sum256([]byte(text))
	key := fmt.Sprint(hex.EncodeToString(sum[:]), " ", kinds)
	if viewer := strconv.FormatInt(core.CatalogViewerID(ctx), 10); viewer != "0" && regexp.MustCompile(`\b`+viewer+`\b`).MatchString(text) {
		key += " " + viewer
	}
	return key, nil
}

// viewerState is everything else that decides what a viewer may see: what has
// been written to the catalogue, the revision of the rules, what the viewer has
// watched where the policy asks for it, and the time, to a minute and a half.
// ok is false where that cannot be told.
func (c *Catalog) viewerState(ctx context.Context, policy string) (string, bool) {
	var generation, watched, listed int64
	columns, args := "generation,0,0", []any(nil)
	if strings.Contains(policy, "state_") || strings.Contains(policy, "watchlist_") {
		viewer := core.CatalogViewerID(ctx)
		columns = `generation,COALESCE((SELECT committed FROM state_watch_listing WHERE user_id=?),0),COALESCE((SELECT generation FROM watchlist_items_revision WHERE user_id=?),0)`
		args = []any{viewer, viewer}
	}
	if err := c.db.QueryRowContext(ctx, `SELECT `+columns+` FROM viewer_policy_generation WHERE id=1`, args...).Scan(&generation, &watched, &listed); err != nil {
		return "", false
	}
	return fmt.Sprint(c.writeGen.Load(), generation, watched, listed, c.now().Unix()/100), true
}

// viewerTitles returns which of all titles of kinds the viewer of filters may
// see.
func (c *Catalog) viewerTitles(ctx context.Context, m *titleMatches, kinds searchfile.Kind, filters []core.Filter, wait time.Duration) (titleSet, error) {
	policy, policyArgs, err := c.searchRootAdmission(ctx, filters, "t.key")
	if err != nil {
		return nil, err
	}
	read := func(ctx context.Context, s *searchfile.Snapshot) (titleSet, error) {
		if kinds == childKinds {
			return c.judgeEveryChild(ctx, s, filters, policy, policyArgs)
		}
		return c.judgeEveryTitle(ctx, s, kinds, policy, policyArgs)
	}
	state, ok := c.viewerState(ctx, policy)
	if !ok {
		return read(ctx, m.snapshot)
	}
	titles, err := c.keptViewerTitles(ctx, m, kinds, policy, policyArgs, state, read, wait)
	if errors.Is(err, context.Canceled) && ctx.Err() == nil {
		// It joined a reading in the moment that nobody seemed to want it.
		titles, err = c.keptViewerTitles(ctx, m, kinds, policy, policyArgs, state, read, wait)
	}
	return titles, err
}

func (c *Catalog) keptViewerTitles(ctx context.Context, m *titleMatches, kinds searchfile.Kind, policy string, policyArgs []any, state string, read func(context.Context, *searchfile.Snapshot) (titleSet, error), wait time.Duration) (titleSet, error) {
	key, err := c.policyKey(ctx, kinds, policy, policyArgs)
	if err != nil {
		return nil, err
	}
	sets := &c.viewerSets
	sets.mu.Lock()
	if set := sets.sets[key]; set != nil && set.serves(state) {
		if changed, ok := c.searchFile.changed.since(set.read); ok {
			set.used = time.Now()
			sets.mu.Unlock()
			return c.broughtUp(ctx, m, set, changed, policy, policyArgs)
		}
	}
	reading := sets.reading[key]
	if reading == nil && c.beginBackground() {
		reading = &viewerReading{done: make(chan struct{})}
		if sets.reading == nil {
			sets.reading, sets.sets = map[string]*viewerReading{}, map[string]*viewerSet{}
		}
		sets.reading[key] = reading
		sets.begun++
		go c.readViewerSet(ctx, m.snapshot, key, state, reading, read)
	}
	if reading != nil {
		reading.wait.Add(1)
		reading.asked.Store(time.Now().UnixNano())
	}
	sets.mu.Unlock()
	if reading == nil {
		return nil, context.Canceled
	}
	defer reading.wait.Add(-1)
	var late <-chan time.Time
	if wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		late = timer.C
	}
	select {
	case <-reading.done:
		if reading.err != nil {
			return nil, reading.err
		}
		changed, known := c.searchFile.changed.since(reading.set.read)
		if !known && wait > 0 {
			// More has changed than is remembered: the number is not exact.
			return nil, errTotalLater
		}
		return c.broughtUp(ctx, m, reading.set, changed, policy, policyArgs)
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-late:
		return nil, errTotalLater
	}
}

// readViewerSet reads all titles once for a policy, behind the search that asked
// first. It ends when nobody waits for it and nobody has asked for a while.
func (c *Catalog) readViewerSet(ctx context.Context, snapshot *searchfile.Snapshot, key, state string, reading *viewerReading, read func(context.Context, *searchfile.Snapshot) (titleSet, error)) {
	defer c.background.Done()
	ctx, cancel := c.shutdownContext(ctx)
	defer cancel()
	go func() {
		tick := time.NewTicker(viewerSetWanted / 4)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if reading.wait.Load() == 0 && time.Since(time.Unix(0, reading.asked.Load())) > viewerSetWanted {
					cancel()
				}
			}
		}
	}()
	began := time.Now()
	titles, err := read(ctx, snapshot)
	ended := time.Now()
	reading.set, reading.err = &viewerSet{snapshot: snapshot, titles: titles, state: state, read: began, ended: ended, used: ended}, err
	sets := &c.viewerSets
	sets.mu.Lock()
	delete(sets.reading, key)
	if err == nil {
		sets.keep(key, reading.set)
	}
	sets.mu.Unlock()
	close(reading.done)
}

// keep stores an answer in place of the one used longest ago.
func (s *viewerSets) keep(key string, set *viewerSet) {
	if len(s.sets) >= viewerSetsHeld && s.sets[key] == nil {
		var oldest string
		for key, set := range s.sets {
			if oldest == "" || set.used.Before(s.sets[oldest].used) {
				oldest = key
			}
		}
		delete(s.sets, oldest)
	}
	s.sets[key] = set
}

// broughtUp is set for the titles of m, with those judged again that changed
// since it was read.
func (c *Catalog) broughtUp(ctx context.Context, m *titleMatches, set *viewerSet, changed []int64, policy string, policyArgs []any) (titleSet, error) {
	if set.snapshot == m.snapshot {
		return set.titles, nil
	}
	var again []uint32
	titles := set.titles
	if set.snapshot.Names() != m.snapshot.Names() {
		// Titles came or went: the others have another place now.
		titles = newTitleSet(m.snapshot.Len())
		at := uint32(0)
		for ord := range uint32(m.snapshot.Len()) {
			key := m.snapshot.Key(ord)
			for int(at) < set.snapshot.Len() && set.snapshot.Key(at) < key {
				at++
			}
			if int(at) < set.snapshot.Len() && set.snapshot.Key(at) == key {
				if set.titles.has(at) {
					titles.add(ord)
				}
			} else {
				again = append(again, ord)
			}
		}
	}
	for _, key := range changed {
		if ord, ok := m.snapshot.Find(key); ok {
			again = append(again, ord)
		}
	}
	if len(again) > 0 {
		if &titles[0] == &set.titles[0] {
			titles = slices.Clone(titles)
		}
		for _, ord := range again {
			titles.remove(ord)
		}
		if err := c.judgeMatches(ctx, m, again, policy, policyArgs, titles.add); err != nil {
			return nil, err
		}
	}
	return titles, nil
}

// readInParts runs read for a few parts of the titles of kinds side by side.
// from and to are the first and the last key of a part.
func readInParts(s *searchfile.Snapshot, kinds searchfile.Kind, read func(from, to int64, take func(uint32)) error) (titleSet, error) {
	var of []uint32
	for ord := range uint32(s.Len()) {
		if s.Kind(ord)&kinds != 0 {
			of = append(of, ord)
		}
	}
	parts := make([]titleSet, viewerSetReaders)
	errs := make([]error, viewerSetReaders)
	var all sync.WaitGroup
	for i := range parts {
		from, to := i*len(of)/viewerSetReaders, (i+1)*len(of)/viewerSetReaders-1
		if to < from {
			continue
		}
		all.Go(func() {
			parts[i] = newTitleSet(s.Len())
			errs[i] = read(s.Key(of[from]), s.Key(of[to]), parts[i].add)
		})
	}
	all.Wait()
	set := newTitleSet(s.Len())
	for _, part := range parts {
		for i, word := range part {
			set[i] |= word
		}
	}
	return set, errors.Join(errs...)
}

// judgeEveryTitle reads the titles of kinds in key order.
func (c *Catalog) judgeEveryTitle(ctx context.Context, s *searchfile.Snapshot, kinds searchfile.Kind, policy string, policyArgs []any) (titleSet, error) {
	db := c.metadataReader(ctx)
	statement := store.PlanOnce(db, "SELECT t.key FROM catalog_titles t WHERE t.key>=? AND t.key<=? AND ("+c.forManyTitles(policy)+")")
	return readInParts(s, kinds, func(from, to int64, take func(uint32)) error {
		return c.readMatchKeys(ctx, s, statement, append([]any{from, to}, policyArgs...), take)
	})
}

// forManyTitles is where for a reading of all titles. On PostgreSQL the planner
// chooses.
func (c *Catalog) forManyTitles(where string) string {
	if store.DialectOf(c.db) == store.Postgres {
		return where
	}
	return forManyTitles(where)
}

// childFacts are the columns of a season or episode that a rule about its series
// may read.
var childFacts = []string{"show_key", "content_rating", "content_rating_rank", "enforcement_rating", "collection_name", "key"}

// childKeyRules are the only questions about the key of a season or episode that
// a group can answer: whether it has a keyword or a tag of its own. Those that
// have one stand alone in their group.
func childKeyRules(alias string) []string {
	return []string{"(" + alias + ".key IN (SELECT ak.key FROM catalog_keywords ak ", "ot.key IN (t.key," + alias + ".key)", "ot.key=" + alias + ".key"}
}

// groupedBySeries reports whether show can be asked about a group of alias.
func groupedBySeries(alias, show string) bool {
	for _, column := range regexp.MustCompile(`\b`+alias+`\.([a-z_]+)`).FindAllStringSubmatch(show, -1) {
		if !slices.Contains(childFacts, column[1]) {
			return false
		}
	}
	for _, rule := range childKeyRules(alias) {
		show = strings.ReplaceAll(show, rule, "")
	}
	// Not the key of another table whose name ends like alias ("ce.key").
	return !regexp.MustCompile(`\b` + alias + `\.key\b`).MatchString(show)
}

// childGroup is seasons or episodes of one series with the same facts.
type childGroup struct {
	Show        int64
	Rating      string
	Rank        int64
	Enforcement string
	Collection  string
	Key         int64 // of one that has a keyword or a tag of its own, else 0
}

// judgeEveryChild judges all seasons and episodes: each by the rules about itself,
// and their series once for all that have the same facts. Rules that ask for
// more of an episode are answered by a look at each.
func (c *Catalog) judgeEveryChild(ctx context.Context, s *searchfile.Snapshot, filters []core.Filter, policy string, policyArgs []any) (titleSet, error) {
	set := newTitleSet(s.Len())
	for _, typ := range []core.MediaType{core.TypeSeason, core.TypeEpisode} {
		alias := map[core.MediaType]string{core.TypeEpisode: "e", core.TypeSeason: "s"}[typ]
		grouped := true
		var rules []childRules
		for _, f := range filters {
			if f.Type != typ {
				continue
			}
			f = c.viewerPaging(ctx, f)
			f.SearchVisibility, f.SearchRestricted = true, core.CatalogViewerRestricted(ctx)
			if f.ChildVisibility == nil {
				policy := f
				f.ChildVisibility = &policy
			}
			var one childRules
			var err error
			if typ == core.TypeEpisode {
				one, err = c.storedEpisodeRules(ctx, f)
			} else {
				one, err = c.storedSeasonRules(ctx, f, true)
			}
			if err != nil {
				return nil, err
			}
			one.show = c.forManyTitles(one.show)
			grouped = grouped && groupedBySeries(alias, one.show)
			rules = append(rules, one)
		}
		if len(rules) == 0 {
			continue
		}
		if !grouped {
			part, err := c.judgeEveryTitle(ctx, s, searchKinds[string(typ)], policy, policyArgs)
			if err != nil {
				return nil, err
			}
			set.union(part)
			continue
		}
		for _, rule := range rules {
			part, err := readInParts(s, searchKinds[string(typ)], func(from, to int64, take func(uint32)) error {
				return c.judgeChildrenBySeries(ctx, s, alias, rule, from, to, take)
			})
			if err != nil {
				return nil, err
			}
			set.union(part)
		}
	}
	return set, nil
}

func (s titleSet) union(other titleSet) {
	for i, word := range other {
		s[i] |= word
	}
}

func (c *Catalog) judgeChildrenBySeries(ctx context.Context, s *searchfile.Snapshot, alias string, rule childRules, from, to int64, take func(uint32)) error {
	db := c.metadataReader(ctx)
	a := alias + "."
	rows, err := store.QueryReadWithoutJIT(ctx, db, store.PlanOnce(db, "SELECT "+a+"key,"+a+"show_key,"+a+"content_rating,"+a+"content_rating_rank,"+a+"enforcement_rating,"+a+"collection_name,"+
		"CASE WHEN "+a+"key IN (SELECT key FROM catalog_keywords WHERE key>="+titleKeyBound+") OR "+a+"key IN (SELECT key FROM catalog_owner_tags WHERE key>="+titleKeyBound+") THEN "+a+"key ELSE 0 END"+
		" FROM catalog_titles "+alias+" WHERE "+a+"key>=? AND "+a+"key<=? AND "+searchWithoutAlias(a+"key")+" AND "+strings.Join(rule.own, " AND ")),
		append([]any{from, to}, rule.ownArgs...)...)
	if err != nil {
		return err
	}
	groups := map[childGroup][]uint32{}
	for rows.Next() {
		var key int64
		var g childGroup
		if err := rows.Scan(&key, &g.Show, &g.Rating, &g.Rank, &g.Enforcement, &g.Collection, &g.Key); err != nil {
			rows.Close()
			return err
		}
		if ord, ok := s.Find(key); ok {
			groups[g] = append(groups[g], ord)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	asked := make([]childGroup, 0, len(groups))
	for g := range groups {
		asked = append(asked, g)
	}
	// In the order of the series' rows.
	slices.SortFunc(asked, func(a, b childGroup) int { return cmp.Compare(a.Show, b.Show) })
	source := `(SELECT key AS place,value->>0 AS show_key,value->>1 AS content_rating,value->>2 AS content_rating_rank,value->>3 AS enforcement_rating,value->>4 AS collection_name,value->>5 AS key FROM json_each(?)) ` + alias
	if store.DialectOf(c.db) == store.Postgres {
		source = `(SELECT place-1 AS place,CAST(value->>0 AS BIGINT) AS show_key,value->>1 AS content_rating,CAST(value->>2 AS BIGINT) AS content_rating_rank,value->>3 AS enforcement_rating,value->>4 AS collection_name,CAST(value->>5 AS BIGINT) AS key
			FROM json_array_elements(CAST(? AS JSON)) WITH ORDINALITY AS r(value,place) OFFSET 0) ` + alias
	}
	statement := store.PlanOnce(db, "SELECT "+a+"place FROM "+source+" WHERE EXISTS(SELECT 1 FROM catalog_titles t WHERE t.key="+a+"show_key AND t.adult=0 AND "+rule.show+" LIMIT 1 OFFSET 0)")
	for chunk := range slices.Chunk(asked, judgedAtOnce) {
		list := make([][6]any, len(chunk))
		for i, g := range chunk {
			list[i] = [6]any{g.Show, g.Rating, g.Rank, g.Enforcement, g.Collection, g.Key}
		}
		raw, err := json.Marshal(list)
		if err != nil {
			return err
		}
		rows, err := store.QueryReadWithoutJIT(ctx, db, statement, append([]any{string(raw)}, rule.showArgs...)...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var place int
			if err := rows.Scan(&place); err != nil {
				rows.Close()
				return err
			}
			for _, ord := range groups[chunk[place]] {
				take(ord)
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
	}
	return nil
}

// changedKeys remembers which titles the file took in lately, so that they are
// judged again where an answer about all titles is older.
type changedKeys struct {
	mu   sync.Mutex
	list []changedKey
	from time.Time // before this it has forgotten some
}

type changedKey struct {
	key int64
	at  time.Time
}

const (
	changedKeysFor  = 15 * time.Minute
	changedKeysMost = 200_000
)

func (c *changedKeys) add(keys []int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	for _, key := range keys {
		c.list = append(c.list, changedKey{key, now})
	}
	old := max(0, len(c.list)-changedKeysMost)
	for old < len(c.list) && now.Sub(c.list[old].at) > changedKeysFor {
		old++
	}
	if old > 0 {
		c.from = c.list[old-1].at
		c.list = slices.Clone(c.list[old:])
	}
}

// since returns the titles taken in since at. ok is false when it no longer
// knows them all.
func (c *changedKeys) since(at time.Time) (keys []int64, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	seen := map[int64]bool{}
	for i := len(c.list) - 1; i >= 0 && !c.list[i].at.Before(at); i-- {
		if key := c.list[i].key; !seen[key] {
			seen[key] = true
			keys = append(keys, key)
		}
	}
	return keys, at.After(c.from)
}
