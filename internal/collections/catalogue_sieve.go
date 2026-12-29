package collections

import (
	"context"
	"math/rand/v2"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A rule like "since 1990" matches most of the catalogue, and a collection without a rule
// all of it. Of millions of titles a list keeps maxMembers, so the evaluation reads them a
// piece at a time, applies the spec to each piece, and holds only those that are among the
// first by the spec's order; of the others it holds how many they are.

// judgement is what the reading of the catalogue found about a title.
type judgement uint8

const (
	unjudged judgement = iota
	matches
	// matchesNoShared: with match "any" a per-viewer rule can still admit it.
	matchesNoShared
)

// passedOver are the titles that match and are not held.
type passedOver struct {
	read bool // the catalogue had titles to judge
	more int  // how many match
	// drawn, for the random order, are all that match. Which are kept is drawn from them.
	drawn []drawnTitle
	// waiting, for an order by an air date, are all series that match. Their dates are
	// looked up together, and which are kept is known then.
	waiting []waitingShow
}

type waitingShow struct {
	key      core.RatingKey
	pop      float64
	airDate  int64
	unshared bool
}

type drawnTitle struct {
	key      core.RatingKey
	unshared bool
}

// catalogueSieve applies a spec to the catalogue's titles.
type catalogueSieve struct {
	sp              core.CollectionSpec
	rules, excludes []*rule
	ec              *evalCtx
	now             time.Time
	anyPersonal     bool
	named           map[core.RatingKey]bool // read apart, never let go
	fits            func(*entry) bool       // the spec's type, release window and removed titles
	scoped          bool

	// What the statement has not applied, and what of that a title's own row decides.
	leftRules, leftExcludes []*rule
	rowRules, rowExcludes   []*rule
	decidedAny              bool // the statement gives only titles that match one of the rules
	facts                   catalog.MirrorFacts
	held                    [2]heldTitles // what meets a shared rule, and what may meet a viewer's
	open                    []*entry      // titles that can't be judged yet
	out                     passedOver
}

// moves reports whether nothing is known of a title yet: a refresh can change a coming
// title's date and what else it has.
func (sv *catalogueSieve) moves(e *entry) bool {
	return sv.coming() && e.released > sv.now.Unix()
}

func (sv *catalogueSieve) coming() bool {
	return sv.sp.ReleaseMode == "upcoming" || sv.sp.ReleaseMode == "mixed"
}

func (sv *catalogueSieve) airRules() bool {
	return slices.ContainsFunc(sv.rules, (*rule).airDateRule) || slices.ContainsFunc(sv.excludes, (*rule).airDateRule)
}

func airSort(sp core.CollectionSpec) bool {
	return sp.Sort == "latestEpisode" || sp.Sort == "latestSeasonPremiere"
}

// factsOf is what the rules look at beside a title's own row.
func factsOf(rules []*rule) (f catalog.MirrorFacts) {
	for _, r := range rules {
		switch r.field {
		case "genre":
			f.Genres = true
		case "country":
			f.Countries = true
		case "studio", "network":
			f.Studios = true
		case "keyword":
			f.Keywords = true
		case "person":
			f.Credits = true
		case "contentRating":
			f.Ratings = true
		case "displayAddedAt":
			f.Added = true
		}
		c := factsOf(r.children)
		f = catalog.MirrorFacts{Genres: f.Genres || c.Genres, Countries: f.Countries || c.Countries, Studios: f.Studios || c.Studios,
			Keywords: f.Keywords || c.Keywords, Credits: f.Credits || c.Credits, Ratings: f.Ratings || c.Ratings, Added: f.Added || c.Added}
	}
	return f
}

// filter is the condition the catalogue is read with. It notes which rules that applies
// exactly: they are not applied again, and their facts are not read.
func (sv *catalogueSieve) filter(d store.Dialect) catalogueFilter {
	decided := map[*rule]bool{}
	f := admitAll
	if !sv.anyPersonal {
		f = catalogueRulesFilter(d, sv.rules, sv.excludes, sv.sp.Match, sv.ec)
		// A title that is judged later is judged by all rules.
		if !sv.coming() {
			exact := 0
			for _, r := range sv.rules {
				if catalogueRuleFilter(d, r, sv.ec).exact {
					decided[r] = true
					exact++
				}
			}
			if sv.sp.Match == MatchAny {
				sv.decidedAny = exact == len(sv.rules)
				if !sv.decidedAny {
					clear(decided) // which of them matched is not known
				}
			}
			for _, x := range sv.excludes {
				if f := catalogueRuleFilter(d, x, sv.ec); f.exact && f.bounded {
					decided[x] = true
				}
			}
		}
	}
	if sv.coming() {
		f.where = "(" + f.where + ") OR t.released_ts>?"
		f.args = append(slices.Clone(f.args), sv.now.Unix())
	}
	left := func(rules []*rule) (left, byRow []*rule) {
		for _, r := range rules {
			if decided[r] {
				continue
			}
			left = append(left, r)
			if factsOf([]*rule{r}) == (catalog.MirrorFacts{}) {
				byRow = append(byRow, r)
			}
		}
		return left, byRow
	}
	sv.leftRules, sv.rowRules = left(sv.rules)
	sv.leftExcludes, sv.rowExcludes = left(sv.excludes)
	sv.facts = factsOf(append(slices.Clone(sv.leftRules), sv.leftExcludes...))
	sv.facts.Added = sv.facts.Added || sv.sp.Sort == "added"
	return f
}

// largeRead is how many titles make an evaluation wait for its turn.
const largeRead = 20_000

// sieveCatalogue judges the catalogue's titles and adds those it holds to snap.
func (s *Service) sieveCatalogue(ctx context.Context, sv *catalogueSieve, snap *snapshot) error {
	f := sv.filter(store.DialectOf(s.db))
	if sv.airRules() {
		// Which series have such a date is known without the titles. A title that a source
		// names can still get its date from TMDB; those are judged after this.
		if err := s.evalAirRules(ctx, &sv.sp, nil, nil, sv.rules, sv.excludes, sv.ec); err != nil {
			return err
		}
	}
	keys, err := s.mirror.KeysWhere(ctx, f.where, f.args, false)
	if err != nil {
		return err
	}
	if len(keys) > largeRead {
		keys = nil // not while it waits
		done, err := s.largeTurn(ctx)
		if err != nil {
			return err
		}
		defer done()
		if keys, err = s.mirror.KeysWhere(ctx, f.where, f.args, false); err != nil {
			return err
		}
	}
	slices.Sort(keys)
	sv.out.read = len(keys) > 0
	for start := 0; start < len(keys); start += pieceTitles {
		if err := s.sievePiece(ctx, sv, keys[start:min(start+pieceTitles, len(keys))]); err != nil {
			return err
		}
		core.NoteProgress(ctx, 0)
	}
	for i := range sv.held {
		for _, c := range sv.held[i].best(sv) {
			snap.order = append(snap.order, c.e)
		}
	}
	snap.order = append(snap.order, sv.open...)
	snap.passed = sv.out
	return nil
}

func (s *Service) sievePiece(ctx context.Context, sv *catalogueSieve, keys []core.RatingKey) error {
	titles, err := s.mirror.TitleRows(ctx, keys)
	if err != nil {
		return err
	}
	in := newInterner()
	// What a title's own row decides comes first: nothing else is read of one it rules out.
	titles = slices.DeleteFunc(titles, func(t core.Title) bool {
		if sv.named[t.Key] {
			return true
		}
		e := entryFromTitle(t, in, sv.now)
		return !sv.moves(e) && sv.failsByRow(e)
	})
	moves := func(t core.Title) bool { return sv.coming() && t.Released.After(sv.now) }
	if sv.scoped && len(titles) > 0 {
		of := make([]core.RatingKey, 0, len(titles))
		for _, t := range titles {
			if !moves(t) {
				of = append(of, t.Key)
			}
		}
		members, err := s.scopedMembers(ctx, sv.sp, of)
		if err != nil {
			return err
		}
		titles = slices.DeleteFunc(titles, func(t core.Title) bool { return !moves(t) && !members[t.Key] })
	}
	if err := s.mirror.AddFacts(ctx, titles, sv.facts, sv.now); err != nil {
		return err
	}
	for _, t := range titles {
		sv.judge(entryFromTitle(t, in, sv.now))
	}
	return nil
}

// failsByRow reports whether the spec's type and dates, or a rule that needs no other
// facts, rule the title out.
func (sv *catalogueSieve) failsByRow(e *entry) bool {
	if !sv.fits(e) || slices.ContainsFunc(sv.rowExcludes, func(x *rule) bool { return x.match(e, sv.ec) }) {
		return true
	}
	return sv.sp.Match != MatchAny && slices.ContainsFunc(sv.rowRules, func(r *rule) bool { return !r.match(e, sv.ec) })
}

func (sv *catalogueSieve) judge(e *entry) {
	if sv.moves(e) {
		sv.open = append(sv.open, e)
		return
	}
	shared := sv.matchesRules(e)
	if !shared && !sv.anyPersonal {
		return
	}
	if slices.ContainsFunc(sv.leftExcludes, func(x *rule) bool { return x.match(e, sv.ec) }) {
		return
	}
	e.judged = matches
	group := 0
	if !shared {
		e.judged, group = matchesNoShared, 1
	}
	if sv.sp.Sort == "random" {
		sv.out.drawn = append(sv.out.drawn, drawnTitle{e.key, !shared})
		return
	}
	if airSort(sv.sp) && e.typ == core.TypeShow {
		sv.out.waiting = append(sv.out.waiting, waitingShow{key: e.key, pop: e.pop, unshared: !shared})
		return
	}
	if sv.held[group].add(sv, e) && shared {
		sv.out.more++
	}
}

func (sv *catalogueSieve) matchesRules(e *entry) bool {
	if len(sv.rules) == 0 {
		return !sv.anyPersonal // the viewer's rule is the only one
	}
	return sv.decidedAny || matchesRules(&cand{e: e}, sv.leftRules, sv.sp.Match, sv.ec)
}

// heldTitles are the first maxMembers of the titles it was given.
type heldTitles struct {
	cs    []*cand
	worst *cand // the last of a full list
}

// add reports whether a title was let go for it.
func (h *heldTitles) add(sv *catalogueSieve, e *entry) bool {
	mode, desc := sv.order()
	c := &cand{e: e}
	if h.worst != nil && !candBefore(c, h.worst, mode, desc) {
		return true
	}
	full := len(h.cs) >= keepMost
	h.cs = append(h.cs, c)
	if len(h.cs) == 2*keepMost {
		h.cut(sv)
	}
	return full
}

func (h *heldTitles) cut(sv *catalogueSieve) {
	mode, desc := sv.order()
	sortCands(h.cs, mode, desc, 0)
	if len(h.cs) >= keepMost {
		clear(h.cs[keepMost:])
		h.cs = h.cs[:keepMost]
		h.worst = h.cs[keepMost-1]
	}
}

func (h *heldTitles) best(sv *catalogueSieve) []*cand {
	h.cut(sv)
	return h.cs
}

// order is the spec's order among the catalogue's titles.
func (sv *catalogueSieve) order() (mode string, desc bool) {
	if sv.sp.Sort == "source" {
		return "popularity", true // the catalogue's own order
	}
	return sv.sp.Sort, sv.sp.SortDesc
}

// draw puts titles into the day's random order, those that meet a shared rule first.
func draw(titles []drawnTitle, seed uint64) []drawnTitle {
	slices.SortFunc(titles, func(a, b drawnTitle) int { return compareKeys(a.key, b.key) })
	r := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	r.Shuffle(len(titles), func(i, j int) { titles[i], titles[j] = titles[j], titles[i] })
	out := make([]drawnTitle, 0, min(len(titles), keepMost))
	for _, unshared := range []bool{false, true} {
		for _, t := range titles {
			if t.unshared == unshared && len(out) < keepMost {
				out = append(out, t)
			}
		}
	}
	return out
}

// firstByAirDate returns the series among waiting that can be among the kept ones, now that
// their dates are known, and how many others meet a shared rule.
func firstByAirDate(waiting []waitingShow, desc bool) (first []*cand, more int) {
	slices.SortFunc(waiting, func(a, b waitingShow) int {
		if airDateBefore(a.airDate, b.airDate, a.pop, b.pop, a.key, b.key, desc) {
			return -1
		}
		return 1
	})
	var held [2]int
	for _, w := range waiting {
		group, judged := 0, matches
		if w.unshared {
			group, judged = 1, matchesNoShared
		}
		if held[group] == keepMost {
			if !w.unshared {
				more++
			}
			continue
		}
		held[group]++
		first = append(first, &cand{e: &entry{key: w.key, typ: core.TypeShow, pop: w.pop, judged: judged}, airDate: w.airDate})
	}
	return first, more
}

// largeTurn waits for a place for a large evaluation that somebody waits for: a test
// view or a list that is opened. There are two. The builds behind a save and the
// refreshes have a turn of their own (buildTurn), so nobody waits for those.
func (s *Service) largeTurn(ctx context.Context) (done func(), err error) {
	if ctx.Value(hasTurnKey{}) != nil {
		return func() {}, nil
	}
	resume := core.PauseProgress(ctx)
	select {
	case s.largeWaited <- struct{}{}:
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
	resume()
	return func() { <-s.largeWaited }, nil
}

// fillEntries reads the facts of the titles among keys that were judged without them.
func (s *Service) fillEntries(ctx context.Context, snap *snapshot, keys []core.RatingKey) error {
	var missing []core.RatingKey
	for _, k := range keys {
		if e := snap.entries[k]; (e == nil || e.judged != unjudged) && !k.IsPluginKey() {
			missing = append(missing, k)
		}
	}
	items, err := s.namedCatalogue(ctx, missing, snap.builtAt, false)
	if err != nil {
		return err
	}
	in := newInterner()
	for _, item := range items {
		snap.entries[item.title.Key] = entryFromTitle(item.title, in, snap.builtAt)
	}
	return nil
}
