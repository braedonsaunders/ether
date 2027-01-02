package catalog

import (
	"cmp"
	"container/heap"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/searchfile"
	"github.com/braedonsaunders/ether/internal/store"
)

// How a query is asked of the search file. A query becomes a few arms: "the
// name is exactly this", "a name begins so", "a name has all the words", each
// with a score of its own. A title's score is that of its best arm plus its
// popularity, so within an arm titles stand in the order of their popularity,
// and equal ones in key order.

// The tiers of a match, best first, and the score each begins with, in
// thousandths.
const (
	matchExact = iota
	matchNear
	matchNameStart
	matchWordStart
	matchInside
	matchCorrected
)

var matchBase = [...]int{1000, 960, 840, 720, 570, 500}

// The score of an exact match on the name of a film's series, on another name
// of a title, and on a title that lacks the article the viewer typed.
const (
	matchSeriesBase    = 1000 * searchFranchiseScore
	matchOtherNameBase = 920
	matchNoArticleBase = 890
)

const (
	rootKinds  = searchfile.Movie | searchfile.Show
	childKinds = searchfile.Season | searchfile.Episode
)

// matchArm is one way for a title to answer the query.
type matchArm struct {
	names    []string // expressions; a title has a name for each
	own      bool     // only the title's own names count
	series   bool     // the name is that of a film's series
	kinds    searchfile.Kind
	tier     int
	base     int // instead of the tier's
	nameRank core.TitleNameRank
	year     int // the title is of this year
	notYear  int // or of another than this
	minRank  int // the title is at least this well known
	// child: seasons and episodes in a search for films or shows. A library
	// holds dozens of episodes called "Home": they have no name rank and
	// searchChildDiscount.
	child bool
}

func (a matchArm) score() int {
	base := matchBase[a.tier]
	if a.base > 0 {
		base = a.base
	}
	if a.child {
		// Off the base alone, so that an arm stays in the order of popularity.
		return int(math.Round(float64(base) * searchChildDiscount))
	}
	return base
}

// titleMatches is a query asked of one state of the file: the page, the total
// and the exact names of a response agree.
type titleMatches struct {
	ix       *searchfile.Index
	snapshot *searchfile.Snapshot
	arms     []matchArm
	found    map[string][]uint32 // what each expression found
	hits     []titleHit          // all arms together (all)
	joined   bool
	cost     searchCost

	mu     sync.Mutex
	absent map[core.RatingKey]bool // titles the file does not have: the database neither (notStored)
}

// searchCost is where the time of a search went, for the log of a slow one.
type searchCost struct {
	file   time.Duration // asking the file of names
	pages  int64
	people time.Duration // finding people and their titles
	judge  time.Duration // asking which titles the viewer may see
	asked  int           // titles asked about one by one

	exceptions time.Duration // reading what is not simply in scope
	outside    time.Duration // looking up titles from outside the library
	rows       time.Duration // reading what is shown
}

// slowSearch is from when on a search is worth a line in the log.
const slowSearch = 700 * time.Millisecond

func (c *Catalog) noteSlowSearch(m *titleMatches, began time.Time, total int) {
	took := time.Since(began)
	if m == nil || took < slowSearch {
		return
	}
	ms := func(d time.Duration) int64 { return d.Milliseconds() }
	c.log.Info("search: slow", "took_ms", ms(took), "names_file_ms", ms(m.cost.file), "names_file_pages", m.cost.pages,
		"people_ms", ms(m.cost.people), "may_see_ms", ms(m.cost.judge), "titles_asked", m.cost.asked, "exceptions_ms", ms(m.cost.exceptions),
		"outside_ms", ms(m.cost.outside), "rows_ms", ms(m.cost.rows), "found", len(m.hits), "total", total)
}

type titleMatchesKey struct{}

func titleMatchesFrom(ctx context.Context) *titleMatches {
	m, _ := ctx.Value(titleMatchesKey{}).(*titleMatches)
	return m
}

// titleHit is a title that was found, by ordinal. Half a million titles have a
// word like "the", so it is small.
type titleHit struct {
	ord   uint32
	score int16
	name  uint8 // core.TitleNameRank
	named bool  // the name answers the query, or begins with it
}

func (h titleHit) nameRank() core.TitleNameRank { return core.TitleNameRank(h.name) }

// errSearchNotReady: the file is being made. Callers ask StoredSearchReady
// first; a file lost in between ends the one search that ran into it.
var errSearchNotReady = errors.New("the search file is being made")

// matchTitles compiles query for the kinds in types. exactOnly keeps to titles
// of exactly that name. With several words one name must hold them all, but for
// the picker (anyName), which scores the names of what it finds itself.
func (c *Catalog) matchTitles(ctx context.Context, query searchQuery, types []core.MediaType, exactOnly, anyName bool) (*titleMatches, error) {
	return c.matchTitlesAs(ctx, query, types, exactOnly, matchBuilder{anyName: anyName})
}

func (c *Catalog) matchTitlesAs(ctx context.Context, query searchQuery, types []core.MediaType, exactOnly bool, b matchBuilder) (*titleMatches, error) {
	ix, err := c.namesIndex(ctx)
	if err != nil {
		return nil, err
	}
	if ix == nil {
		return nil, errSearchNotReady
	}
	if err := c.catchUpSearch(ctx, ix); err != nil {
		return nil, err
	}
	m := &titleMatches{ix: ix, snapshot: ix.Snapshot()}
	var kinds searchfile.Kind
	for _, typ := range types {
		kinds |= searchKinds[string(typ)]
	}
	if kinds == 0 || query.join == "" {
		return m, nil
	}
	b.titleMatches, b.query, b.kinds, b.unspaced = m, query, kinds, core.ScopedSearch(ctx)
	if err := b.build(ctx, exactOnly); err != nil {
		return nil, c.searchFileError(ctx, ix, err)
	}
	return m, nil
}

// searchFileError passes err on; a damaged file is given up, so that the next
// search finds a new one being made.
func (c *Catalog) searchFileError(ctx context.Context, ix *searchfile.Index, err error) error {
	if searchfile.Damaged(err) && c.beginBackground() {
		ctx := context.WithoutCancel(ctx)
		go func() {
			defer c.background.Done()
			c.searchFile.mu.Lock()
			defer c.searchFile.mu.Unlock()
			if c.searchFile.index.Load() == ix {
				c.searchFileFailed(ctx, ix, time.Now(), err)
			}
		}()
	}
	return err
}

type matchBuilder struct {
	*titleMatches
	query    searchQuery
	kinds    searchfile.Kind
	unspaced bool // a word of a script without spaces is found inside a name
	anyName  bool
	// unseen: what answers the query as typed is nothing this viewer may see.
	unseen bool
}

func (b *matchBuilder) add(arm matchArm) {
	if arm.kinds == 0 {
		arm.kinds = b.kinds
	}
	roots, children := arm.kinds&rootKinds, arm.kinds&childKinds
	if roots == 0 || children == 0 {
		b.arms = append(b.arms, arm)
		return
	}
	child := arm
	arm.kinds = roots
	child.kinds, child.child, child.nameRank = children, true, UnmatchedTitleName
	b.arms = append(b.arms, arm, child)
}

func whole(text string, beginning bool) string {
	return searchfile.Token(searchfile.Whole+text, beginning)
}

func withoutArticle(text string, beginning bool) string {
	return searchfile.Token(searchfile.Short+text, beginning)
}

func seriesName(text string, beginning bool) string {
	return searchfile.Token(searchfile.Series+text, beginning)
}

// beginsWith finds the names, with and without their article, that begin with
// text. longer leaves out those that are just that.
func beginsWith(text string, longer bool) []string {
	long := func(token func(string, bool) string) string {
		if longer {
			return searchfile.Without(token(text, true), token(text, false))
		}
		return token(text, true)
	}
	if len([]rune(text)) <= searchShortWord {
		return []string{searchfile.Any(whole(text, true), withoutArticle(text, true))}
	}
	return []string{long(whole), long(withoutArticle)}
}

// searchShortWord: words this short are also found where a name, run together,
// begins with them ("itf" for "It Follows").
const searchShortWord = 3

func (b *matchBuilder) build(ctx context.Context, exactOnly bool) error {
	q := b.query
	isWhole := len(q.words) == 1 || len(q.words[len(q.words)-1]) >= 3
	exact := whole(q.join, false)
	if !isWhole {
		// "spider m" is not yet "Spiderm": the words have to be these.
		parts := []string{exact}
		for _, word := range q.words {
			parts = append(parts, searchfile.Token(word, false))
		}
		exact = searchfile.All(parts...)
	}
	if exactOnly {
		b.add(matchArm{names: []string{exact}, tier: matchExact, nameRank: ExactTitleName})
		return nil
	}
	// A title counts by its own names. Another name it has somewhere in the
	// world counts for less, so that a film nobody knows does not lead with one
	// ("Shining") before the famous film of that title.
	b.add(matchArm{names: []string{exact}, own: true, tier: matchExact, nameRank: ExactTitleName})
	b.add(matchArm{names: []string{exact}, tier: matchExact, base: matchOtherNameBase, nameRank: NearTitleName})
	if isWhole {
		short := []string{withoutArticle(q.join, false)}
		b.add(matchArm{names: short, own: true, tier: matchNear, nameRank: NearTitleName})
		b.add(matchArm{names: short, tier: matchNear, base: matchOtherNameBase, nameRank: NearTitleName})
		if q.noArticle != "" {
			// The viewer typed an article that the title does not have. It
			// leads no group: "the godfather" means the famous film and its
			// sequels before any film called just "Godfather".
			b.add(matchArm{names: []string{whole(q.noArticle, false)}, tier: matchNear, base: matchNoArticleBase})
		}
	}
	b.addEach(beginsWith(q.join, isWhole), matchArm{tier: matchNameStart})
	if q.noArticle != "" {
		b.addEach(beginsWith(q.noArticle, false), matchArm{tier: matchNameStart})
	}
	if q.yearless != nil {
		name := []string{whole(q.yearless.join, false)}
		b.add(matchArm{names: name, tier: matchNear, nameRank: NearTitleName, year: q.year})
		b.add(matchArm{names: name, tier: matchWordStart, notYear: q.year})
		b.addEach(beginsWith(q.yearless.join, false), matchArm{tier: matchWordStart, year: q.year})
	}
	words, missing, err := b.wordArms(ctx, q)
	if err != nil {
		return err
	}
	if relaxed := q.relax(); relaxed != nil && (len(words) == 0 || missing || b.unseen) {
		found := false
		for _, arm := range words {
			if err := b.each(ctx, arm, func(uint32, int) bool { found = true; return false }); err != nil {
				return err
			} else if found {
				break
			}
		}
		found = found && !b.unseen
		if !found {
			more, _, err := b.wordArms(ctx, *relaxed)
			if err != nil {
				return err
			}
			for i := range more {
				more[i].tier = matchCorrected
			}
			words = append(words, more...)
		}
	}
	for _, arm := range words {
		b.add(arm)
	}
	if b.kinds&searchfile.Movie != 0 && len([]rune(q.join)) >= 3 {
		// The series' own name counts as a name of its films: "avengers" means
		// Infinity War before a film nobody knows that is called just that. It
		// counts for a little less than the film's own title, so that The
		// Terminator stays before a newer sequel.
		b.add(matchArm{names: []string{seriesName(q.join, false)}, series: true, kinds: searchfile.Movie, tier: matchNear, base: matchSeriesBase, nameRank: NearTitleName})
		longer := seriesName(q.join, true)
		if len([]rune(q.join)) > searchShortWord {
			longer = searchfile.Without(longer, seriesName(q.join, false))
		}
		b.add(matchArm{names: []string{longer}, series: true, kinds: searchfile.Movie, tier: matchNameStart})
	}
	return b.answers(ctx)
}

// A query this few titles answer as it was typed may be misspelt: then the
// titles that begin with it, corrected, are found too.
const misspeltFew = 10

// The corrected forms of a query that are tried, the nearest first.
const misspeltForms = 48

// How much better known, in thousandths of popularity, a title that the query
// begins has to be than those it names, to come before them: about ten times the
// votes, and a thousand of them. "lord of the rings" is The Fellowship of the
// Ring, not the film of 1978, "big bang" The Big Bang Theory. The Godfather
// stays before Part II, Mad Max before Fury Road.
const (
	begunRankLead = 20
	begunRankMin  = 52
)

// answers adds what depends on how well the arms so far answer the query: a
// famous title that it only begins, and the titles that it is but for a typing
// error. A word can be misspelt and still stand in some name ("the dark
// night"). A correction has to be at least as well known as what the query
// names as typed: "seven" also finds Se7en, "matrix" does not find Matria.
func (b *matchBuilder) answers(ctx context.Context) error {
	q := b.query
	const none = -1
	named, namedScore, answered, best := none, 0, none, 0
	few := map[uint32]bool{}
	for _, arm := range b.arms {
		if arm.child || arm.tier == matchCorrected {
			continue
		}
		confident := arm.score() >= 1000*searchConfident
		if err := b.each(ctx, arm, func(ord uint32, rank int) bool {
			if len(few) < misspeltFew {
				few[ord] = true
			}
			best = max(best, rank)
			if confident {
				answered = max(answered, rank)
			}
			if confident && arm.own {
				named, namedScore = max(named, rank), max(namedScore, arm.score()+rank)
			}
			return true
		}); err != nil {
			return err
		}
	}
	if b.unseen {
		few, answered, best = map[uint32]bool{}, none, 0
	}
	content := 0
	for _, word := range q.words {
		if !isSearchFiller(word) {
			content++
		}
	}
	if content >= 2 && named > none {
		b.add(matchArm{names: []string{searchfile.Any(beginsWith(q.join, true)...)}, own: true, kinds: b.kinds & rootKinds, tier: matchNameStart,
			base: namedScore + 1, nameRank: NearTitleName, minRank: max(begunRankMin, named+begunRankLead)})
	}
	asked := q
	if len(few) < misspeltFew {
		if relaxed := q.relax(); relaxed != nil {
			asked = *relaxed
		}
	} else if answered == none {
		if b.snapshot.NamesWith(q.words[len(q.words)-1]) == 0 {
			// It is being typed: many titles begin with it.
			return nil
		}
		answered = best
	}
	edits := spellDistance(q.join)
	if edits == 0 || q.uncorrected {
		return nil
	}
	for cost, names := range b.correctedForms(asked, edits) {
		// The title and one letter more: a plural, an ending of another
		// alphabet ("Ringu" is Ring), a slip of the finger.
		if at := slices.Index(names, string(q.runes[:len(q.runes)-1])); at >= 0 {
			b.addCorrected([]string{names[at]}, searchSuffixCost, cost, answered)
			names = slices.Delete(slices.Clone(names), at, at+1)
		}
		if len(names) == 0 {
			continue
		}
		b.addCorrected(names, searchCorrectionCost*float64(cost), cost, answered)
		if len(few) < misspeltFew && len(q.runes) >= 5 {
			b.add(matchArm{names: []string{searchfile.Any(anyOf(whole, names, true), anyOf(withoutArticle, names, true))}, tier: matchCorrected,
				base: 860 - int(1000*searchCorrectionCost*float64(cost)), minRank: best})
		}
	}
	return nil
}

func anyOf(token func(string, bool) string, names []string, beginning bool) string {
	out := make([]string, len(names))
	for i, name := range names {
		out[i] = token(name, beginning)
	}
	return searchfile.Any(out...)
}

// addCorrected finds the titles with one of the names, each edits away from the
// query, at a cost.
func (b *matchBuilder) addCorrected(names []string, cost float64, edits, minRank int) {
	off := int(math.Round(1000 * cost))
	near := UnmatchedTitleName
	if edits == 1 {
		near = NearTitleName
	}
	b.add(matchArm{names: []string{anyOf(whole, names, false)}, own: true, tier: matchCorrected, base: 1000 - off, nameRank: near, minRank: minRank})
	b.add(matchArm{names: []string{anyOf(withoutArticle, names, false)}, own: true, tier: matchCorrected, base: 960 - off, minRank: minRank})
	b.add(matchArm{names: []string{searchfile.Any(anyOf(whole, names, false), anyOf(withoutArticle, names, false))}, tier: matchCorrected,
		base: int(math.Round(1000 * altNameScore(1-cost))), minRank: minRank})
	if b.kinds&searchfile.Movie != 0 {
		b.add(matchArm{names: []string{anyOf(seriesName, names, false)}, series: true, kinds: searchfile.Movie, tier: matchCorrected,
			base: matchSeriesBase - off/10, nameRank: near, minRank: minRank})
	}
}

// correctedForms returns the query run together with some of its words
// corrected, by the number of edits: at most edits of them.
func (b *matchBuilder) correctedForms(q searchQuery, edits int) [][]string {
	type form struct {
		text  string
		edits int
	}
	forms := []form{{}}
	for _, word := range q.words {
		ways := []searchfile.Near{{Word: word}}
		if d := min(edits, q.spell(word)); d > 0 && !isSearchFiller(word) {
			ways = append(ways, b.corrections(word, d, searchNearPerWord)...)
		}
		var next []form
		for _, f := range forms {
			for _, way := range ways {
				if f.edits+way.Edits <= edits {
					next = append(next, form{f.text + way.Word, f.edits + way.Edits})
				}
			}
		}
		slices.SortStableFunc(next, func(a, b form) int { return cmp.Compare(a.edits, b.edits) })
		forms = next[:min(len(next), misspeltForms)]
	}
	out := make([][]string, edits+1)
	for _, f := range forms {
		if f.edits > 0 && !slices.Contains(out[f.edits], f.text) {
			out[f.edits] = append(out[f.edits], f.text)
		}
	}
	return out
}

// corrections returns the words of the library within edits of word, the
// nearest first, then the more frequent.
func (b *matchBuilder) corrections(word string, edits, limit int) []searchfile.Near {
	runes := []rune(word)
	if len(runes) > 24 {
		return nil
	}
	typed := map[string]bool{}
	for _, signature := range spellingSignatures(word, edits) {
		typed[signature] = true
	}
	var scratch []int
	return b.snapshot.Near(word, edits, limit, func(other string) (int, bool) {
		letters := []rune(other)
		if len(letters) < 3 || len(letters) > 20 {
			return 0, false
		}
		d := editDistance(runes, letters, edits, &scratch)
		return d, d <= edits && slices.ContainsFunc(spellingSignatures(other, 2), func(s string) bool { return typed[s] })
	})
}

func (b *matchBuilder) addEach(names []string, arm matchArm) {
	for _, name := range names {
		arm.names = []string{name}
		b.add(arm)
	}
}

// matchWord is one word of the query that a name must have.
type matchWord struct {
	text        string
	expression  string
	inside      bool     // found inside a name
	found       bool     // some name has it as typed
	corrections []string // else the words it may have been meant to be
	names       int64    // about how many names have it
}

// wordArms finds the titles that have every word of the query. missing says
// that some word is in no name as it was typed.
func (b *matchBuilder) wordArms(ctx context.Context, q searchQuery) (arms []matchArm, missing bool, err error) {
	var words []matchWord
	for _, text := range q.words {
		if slices.ContainsFunc(words, func(w matchWord) bool { return w.text == text }) || len(q.words) > 1 && isSearchFiller(text) {
			continue
		}
		words = append(words, matchWord{text: text})
	}
	if len(words) == 0 {
		words = []matchWord{{text: q.words[0]}}
	}
	rarest := 0
	for i := range words {
		w := &words[i]
		if err := b.lookUp(ctx, w, q); err != nil {
			return nil, false, err
		}
		missing = missing || !w.found
		if w.names < words[rarest].names {
			rarest = i
		}
	}
	first := words[rarest]
	if first.names == 0 {
		return nil, missing, nil
	}
	arm := func(name string, tier int) {
		names := []string{name}
		if len(words) > 1 && b.anyName {
			for i, w := range words {
				if i != rarest {
					names = append(names, w.any(w.expression))
				}
			}
		} else if len(words) > 1 {
			// One name has them all.
			all := []string{name}
			if name == first.expression {
				all[0] = searchfile.Token(first.text, true)
			}
			for i, w := range words {
				if i != rarest {
					all = append(all, w.any(searchfile.Token(w.text, true)))
				}
			}
			names = []string{searchfile.All(all...)}
		}
		arms = append(arms, matchArm{names: names, tier: tier})
	}
	if first.found {
		tier := matchWordStart
		if first.inside {
			tier = matchInside
		}
		arm(first.expression, tier)
	}
	for _, word := range first.corrections {
		arm(searchfile.Token(word, false), matchCorrected)
	}
	return arms, missing, nil
}

// any is the word as typed or one of its corrections.
func (w matchWord) any(typed string) string {
	var ways []string
	if w.found {
		ways = append(ways, typed)
	}
	for _, word := range w.corrections {
		ways = append(ways, searchfile.Token(word, false))
	}
	return searchfile.Any(ways...)
}

func (b *matchBuilder) lookUp(ctx context.Context, w *matchWord, q searchQuery) error {
	runes := []rune(w.text)
	switch {
	case len(q.words) == 1 && b.unspaced && slices.ContainsFunc(runes, isUnspacedSearchRune):
		w.inside = true
		var parts []string
		if len(runes) <= 2 {
			parts = []string{w.text}
		}
		for i := 0; i+2 <= len(runes) && len(runes) > 2; i++ {
			parts = append(parts, string(runes[i:i+2]))
		}
		for i := range parts {
			parts[i] = searchfile.Token(searchfile.Part+parts[i], false)
		}
		w.expression = searchfile.All(parts...)
	case len(runes) <= searchShortWord:
		w.expression = searchfile.Any(searchfile.Token(w.text, true), whole(w.text, true), withoutArticle(w.text, true))
	default:
		w.expression = searchfile.Token(w.text, true)
	}
	if !w.inside {
		_, longer, _ := b.snapshot.Beginning(w.text, nextSearchPrefix(w.text))
		w.names = b.snapshot.NamesWith(w.text) + longer
	}
	if w.names == 0 && (w.inside || len(runes) <= searchShortWord) {
		set, err := b.find(ctx, w.expression, false, false)
		if err != nil {
			return err
		}
		w.names = int64(len(set))
	}
	w.found = w.names > 0
	limit := searchNearPerWord
	if q.relaxed {
		limit = searchRelaxedNear
	} else if w.found {
		return nil
	}
	if edits := q.spell(w.text); edits > 0 {
		for _, near := range b.corrections(w.text, edits, limit) {
			w.corrections = append(w.corrections, near.Word)
			w.names += near.Names
		}
	}
	return nil
}

// find asks the file once for each expression of a search. The file goes on while
// it is asked: a page and its total are made of the same answers.
func (m *titleMatches) find(ctx context.Context, name string, own, series bool) ([]uint32, error) {
	question := name
	if own {
		question += " own"
	}
	if set, ok := m.found[question]; ok {
		return set, nil
	}
	began, pages := time.Now(), m.ix.Pages()
	defer func() { m.cost.file, m.cost.pages = m.cost.file+time.Since(began), m.cost.pages+m.ix.Pages()-pages }()
	var set []uint32
	var err error
	if series {
		set, err = m.ix.MatchSeries(ctx, m.snapshot, name)
	} else {
		set, err = m.ix.Match(ctx, m.snapshot, name, own)
	}
	if err != nil {
		return nil, err
	}
	if m.found == nil {
		m.found = map[string][]uint32{}
	}
	m.found[question] = set
	return set, nil
}

// each calls fn with every title an arm finds and its popularity, in key order,
// until it returns false.
func (m *titleMatches) each(ctx context.Context, arm matchArm, fn func(ord uint32, rank int) bool) error {
	var set []uint32
	for i, name := range arm.names {
		found, err := m.find(ctx, name, arm.own, arm.series)
		if err != nil {
			return err
		}
		if i == 0 {
			set = found
			continue
		}
		both := make([]uint32, 0, min(len(set), len(found)))
		for _, ord := range set {
			if _, ok := slices.BinarySearch(found, ord); ok {
				both = append(both, ord)
			}
		}
		set = both
	}
	for _, ord := range set {
		if m.snapshot.Kind(ord)&arm.kinds == 0 {
			continue
		}
		if year := m.snapshot.Year(ord); arm.year != 0 && year != arm.year || arm.notYear != 0 && year == arm.notYear {
			continue
		}
		if rank := m.snapshot.Rank(ord); rank >= arm.minRank && !fn(ord, rank) {
			return nil
		}
	}
	return nil
}

// all is every title found, once, with its best score and name, in key order.
// The page, the total and the exact names of a search share it.
func (m *titleMatches) all(ctx context.Context) ([]titleHit, error) {
	if m.joined {
		return m.hits, nil
	}
	total := 0
	for _, arm := range m.arms {
		if len(arm.names) > 0 {
			set, err := m.find(ctx, arm.names[0], arm.own, arm.series)
			if err != nil {
				return nil, err
			}
			total += len(set)
		}
	}
	best := func(have titleHit, arm matchArm, score int) titleHit {
		have.score = max(have.score, int16(score))
		have.name = max(have.name, uint8(arm.nameRank))
		have.named = have.named || arm.tier <= matchNameStart || arm.nameRank > UnmatchedTitleName
		return have
	}
	if total > m.snapshot.Len()/16 {
		// A common word: one place for every title there is.
		places := make([]titleHit, m.snapshot.Len())
		count := 0
		for _, arm := range m.arms {
			base := arm.score()
			if err := m.each(ctx, arm, func(ord uint32, rank int) bool {
				if places[ord].score == 0 {
					count++
				}
				places[ord] = best(places[ord], arm, base+rank)
				return true
			}); err != nil {
				return nil, err
			}
		}
		m.hits = make([]titleHit, 0, count)
		for ord, hit := range places {
			if hit.score > 0 {
				hit.ord = uint32(ord)
				m.hits = append(m.hits, hit)
			}
		}
	} else {
		at := make(map[uint32]int, total)
		for _, arm := range m.arms {
			base := arm.score()
			if err := m.each(ctx, arm, func(ord uint32, rank int) bool {
				i, ok := at[ord]
				if !ok {
					i = len(m.hits)
					at[ord] = i
					m.hits = append(m.hits, titleHit{ord: ord})
				}
				m.hits[i] = best(m.hits[i], arm, base+rank)
				return true
			}); err != nil {
				return nil, err
			}
		}
		slices.SortFunc(m.hits, func(a, b titleHit) int { return cmp.Compare(a.ord, b.ord) })
	}
	m.joined = true
	return m.hits, nil
}

func compareHits(a, b titleHit) int {
	return cmp.Or(cmp.Compare(b.score, a.score), cmp.Compare(a.ord, b.ord))
}

// mergeHits joins two lists in key order.
func mergeHits(a, b []titleHit) []titleHit {
	if len(a) == 0 {
		return b
	}
	if len(b) == 0 {
		return a
	}
	out := make([]titleHit, 0, len(a)+len(b))
	for len(a) > 0 && len(b) > 0 {
		switch {
		case a[0].ord < b[0].ord:
			out, a = append(out, a[0]), a[1:]
		case a[0].ord > b[0].ord:
			out, b = append(out, b[0]), b[1:]
		default:
			hit := a[0]
			hit.score, hit.name, hit.named = max(hit.score, b[0].score), max(hit.name, b[0].name), hit.named || b[0].named
			out, a, b = append(out, hit), a[1:], b[1:]
		}
	}
	return append(append(out, a...), b...)
}

func (m *titleMatches) key(hit titleHit) core.RatingKey {
	return core.RatingKey(m.snapshot.Key(hit.ord))
}

func (m *titleMatches) searchKeys(hits []titleHit) []core.TitleSearchKey {
	out := make([]core.TitleSearchKey, len(hits))
	for i, hit := range hits {
		// Divided once: equal sums are equal scores.
		out[i] = core.TitleSearchKey{Key: m.key(hit), NameRank: hit.nameRank(), Score: float64(hit.score) / 1000}
	}
	return out
}

// matchWindowSlack is how many titles more than it needs a page asks about, for
// those that the viewer may not see.
const matchWindowSlack = 2

// nextWindow is how many titles to ask about next, where need are missing and
// passed of asked were the viewer's: about as many as that takes.
func nextWindow(need, passed, asked int) int {
	return min(need*(asked+1)/(passed+1), 4*asked) + matchWindowSlack
}

// compareMatches is the order of a page: the titles whose name answers the
// query, then the others, each by score and equal ones in key order.
func compareMatches(a, b titleHit) int {
	if named := sameNameGroup(a.nameRank()); named != sameNameGroup(b.nameRank()) {
		if named {
			return -1
		}
		return 1
	}
	return compareHits(a, b)
}

// firstMatches returns the first of hits, in the order of a page, that the viewer
// may see. It asks about no more titles than that takes: with
// nothing in memory each is a read of its own from the disk. known says which are
// admitted where that has been asked already (countMatches). asked reports that the
// database was asked about just these titles now; else they come from an answer
// about all titles, and what is shown has to be asked about again.
func (c *Catalog) firstMatches(ctx context.Context, m *titleMatches, hits []titleHit, known titleSet, viewer *admission, prefix int) (_ []core.TitleSearchKey, asked bool, _ error) {
	if len(hits) == 0 || prefix <= 0 {
		return nil, true, nil
	}
	if known != nil {
		return m.searchKeys(following(hits, known, nil, nil, prefix)), false, nil
	}
	taken := make([]titleHit, 0, min(prefix, len(hits)))
	var last *titleHit
	total := 0
	for width := prefix + matchWindowSlack; len(taken) < prefix; width = nextWindow(prefix-len(taken), len(taken), total) {
		if most := c.searchJudge.keyed(); total+width > most && len(hits) > most {
			// A viewer who may see almost none of them.
			known, err := viewer.seen(ctx, hits, 0)
			if err != nil {
				return nil, false, err
			}
			return m.searchKeys(following(hits, known, nil, nil, prefix)), false, nil
		}
		next := following(hits, nil, viewer.out, last, width)
		ask := make([]uint32, len(next))
		for i, hit := range next {
			ask[i] = hit.ord
		}
		admitted := make(map[uint32]bool, len(next))
		if err := viewer.ask(ctx, ask, func(ord uint32) { admitted[ord] = true }); err != nil {
			return nil, false, err
		}
		for _, hit := range next {
			if admitted[hit.ord] && len(taken) < prefix {
				taken = append(taken, hit)
			}
		}
		if len(next) < width {
			break
		}
		last, total = &next[len(next)-1], total+len(next)
	}
	return m.searchKeys(taken), true, nil
}

// following returns the width first of hits that come after last, of those in
// known if that is given, and without those that are out.
func following(hits []titleHit, known titleSet, out func(uint32) bool, last *titleHit, width int) []titleHit {
	// A heap of the best so far, the worst on top: half a million titles have
	// a word like "the", and a page shows some twenty.
	kept := make(hitHeap, 0, min(width, len(hits)))
	for _, hit := range hits {
		if known != nil && !known.has(hit.ord) || out != nil && out(hit.ord) || last != nil && compareMatches(hit, *last) <= 0 {
			continue
		}
		if len(kept) < width {
			heap.Push(&kept, hit)
		} else if compareMatches(hit, kept[0]) < 0 {
			kept[0] = hit
			heap.Fix(&kept, 0)
		}
	}
	slices.SortFunc(kept, compareMatches)
	return kept
}

type hitHeap []titleHit

func (h hitHeap) Len() int           { return len(h) }
func (h hitHeap) Less(i, j int) bool { return compareMatches(h[i], h[j]) > 0 }
func (h hitHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *hitHeap) Push(x any)        { *h = append(*h, x.(titleHit)) }
func (h *hitHeap) Pop() any {
	last := (*h)[len(*h)-1]
	*h = (*h)[:len(*h)-1]
	return last
}

// allMatches returns every title found that the viewer may see.
func (c *Catalog) allMatches(ctx context.Context, m *titleMatches, viewer *admission) ([]titleHit, error) {
	hits, err := m.all(ctx)
	if err != nil || len(hits) == 0 {
		return nil, err
	}
	admitted, err := viewer.seen(ctx, hits, 0)
	if err != nil {
		return nil, err
	}
	return admittedHits(hits, admitted), nil
}

func admittedHits(hits []titleHit, admitted titleSet) []titleHit {
	out := make([]titleHit, 0, len(hits))
	for _, hit := range hits {
		if admitted.has(hit.ord) {
			out = append(out, hit)
		}
	}
	return out
}

// titleSet is a set of ordinals.
type titleSet []uint64

func newTitleSet(titles int) titleSet { return make(titleSet, titles/64+1) }

func (s titleSet) add(ord uint32)      { s[ord>>6] |= 1 << (ord & 63) }
func (s titleSet) remove(ord uint32)   { s[ord>>6] &^= 1 << (ord & 63) }
func (s titleSet) has(ord uint32) bool { return s[ord>>6]&(1<<(ord&63)) != 0 }

// judgedAtOnce is how many titles one statement judges.
const judgedAtOnce = 2000

// judgeSQL asks which titles of the list bound first policy, about title t, admits.
func (c *Catalog) judgeSQL(policy string) string {
	if store.DialectOf(c.db) == store.Postgres {
		return "SELECT t.key FROM json_array_elements_text(CAST(? AS JSON)) r(value) CROSS JOIN LATERAL (SELECT t.* FROM catalog_titles t WHERE t.key=CAST(r.value AS BIGINT) AND (" + policy + ") OFFSET 0) t"
	}
	return "SELECT t.key FROM json_each(?) r CROSS JOIN catalog_titles t WHERE t.key=r.value AND (" + policy + ")"
}

// judgeMatches asks the database which of the titles policy admits. The policy
// of a viewer with several libraries is tens of kilobytes: it stands in one
// statement, whose text does not depend on the titles, so that a connection
// keeps it prepared.
func (c *Catalog) judgeMatches(ctx context.Context, m *titleMatches, ords []uint32, policy string, policyArgs []any, admit func(uint32)) error {
	began := time.Now()
	defer func() { m.cost.judge, m.cost.asked = m.cost.judge+time.Since(began), m.cost.asked+len(ords) }()
	db := c.metadataReader(ctx)
	statement := store.PlanOnce(db, c.judgeSQL(policy))
	for chunk := range slices.Chunk(ords, judgedAtOnce) {
		keys := make([]int64, len(chunk))
		for i, ord := range chunk {
			keys[i] = m.snapshot.Key(ord)
		}
		raw, err := json.Marshal(keys)
		if err != nil {
			return err
		}
		if err := c.readMatchKeys(ctx, m.snapshot, statement, append([]any{string(raw)}, policyArgs...), admit); err != nil {
			return err
		}
	}
	return nil
}

func (c *Catalog) readMatchKeys(ctx context.Context, s *searchfile.Snapshot, statement string, args []any, take func(uint32)) error {
	rows, err := store.QueryReadWithoutJIT(ctx, c.metadataReader(ctx), statement, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key int64
		if err := rows.Scan(&key); err != nil {
			return err
		}
		if ord, ok := s.Find(key); ok {
			take(ord)
		}
	}
	return rows.Err()
}

// matchPolicy is the condition for a search without a viewer: what the file has
// and nobody is shown.
func matchPolicy() string { return "t.adult=0 AND " + searchWithoutAlias("t.key") }

// rankSource gives hits to a statement as rows of key, name_rank and score.
func (c *Catalog) rankSource(hits []core.TitleSearchKey) (titleRankSource, error) {
	rows := make([][3]any, len(hits))
	for i, hit := range hits {
		rows[i] = [3]any{hit.Key, hit.NameRank, hit.Score}
	}
	raw, err := json.Marshal(rows)
	return titleRankSource{sql: c.searchRootKeySourceSQL(), args: []any{string(raw)}}, err
}

type titleRankSource struct {
	sql  string
	args []any
}

// nameMatches returns up to limit titles by name rank and score, among those a
// search without a viewer may consider.
func (c *Catalog) nameMatches(ctx context.Context, m *titleMatches, minimum core.TitleNameRank, limit int) ([]core.TitleSearchKey, error) {
	found, err := m.all(ctx)
	if err != nil {
		return nil, err
	}
	hits, _, err := c.firstMatches(ctx, m, found, nil, &admission{c: c, m: m, policy: matchPolicy()}, limit)
	if err != nil {
		return nil, err
	}
	hits = slices.DeleteFunc(hits, func(hit core.TitleSearchKey) bool { return hit.NameRank < minimum })
	slices.SortFunc(hits, func(a, b core.TitleSearchKey) int {
		return cmp.Or(cmp.Compare(b.NameRank, a.NameRank), cmp.Compare(b.Score, a.Score), cmp.Compare(a.Key, b.Key))
	})
	return hits[:min(len(hits), limit)], nil
}

// pageNameRanks gives the rendered page how well each title's name answers the
// query. titles are the page's own; the names they have elsewhere are in the file.
func (c *Catalog) pageNameRanks(ctx context.Context, m *titleMatches, query string, titles map[core.RatingKey]core.Title) (map[core.RatingKey]core.TitleNameRank, error) {
	q := parseSearchQuery(query)
	if len(titles) == 0 || q.join == "" {
		return nil, nil
	}
	others, err := c.otherNames(ctx, m, slices.Collect(maps.Keys(titles)))
	if err != nil {
		return nil, err
	}
	q.literalSequels = true
	match := TitleNameMatcher(query)
	out := make(map[core.RatingKey]core.TitleNameRank, len(titles))
	var scratch []int
	for key, t := range titles {
		t.AlternativeTitles = others[key]
		out[key] = match(t)
		if t.Type != core.TypeMovie && t.Type != core.TypeShow {
			continue
		}
		for _, name := range searchNames(t.Title, t.OriginalTitle, t.EnglishTitle, t.AlternativeTitles) {
			if scoreName(q, searchWords(name), &scratch) == 1 {
				out[key] = ExactTitleName
			}
		}
	}
	return out, nil
}

// otherNames returns the names that titles have elsewhere, as folded words: from the
// file, and from the database those of a title that is not in it yet.
func (c *Catalog) otherNames(ctx context.Context, m *titleMatches, keys []core.RatingKey) (map[core.RatingKey][]string, error) {
	wanted := make([]int64, len(keys))
	for i, key := range keys {
		wanted[i] = int64(key)
	}
	names, err := m.ix.OtherNames(ctx, wanted)
	if err != nil {
		return nil, err
	}
	out := make(map[core.RatingKey][]string, len(keys))
	var missing []core.RatingKey
	for _, key := range keys {
		if other, ok := names[int64(key)]; ok {
			out[key] = other
		} else if key > 0 && !key.IsPluginKey() {
			missing = append(missing, key)
		}
	}
	if len(missing) == 0 {
		return out, nil
	}
	order := "key,title"
	if store.DialectOf(c.db) != store.Postgres {
		order = "key,rowid"
	}
	in, args := c.keyMembership("key", false, missing)
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), `SELECT key,title FROM catalog_alt_titles WHERE `+in+` ORDER BY `+order, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		var name string
		if err := rows.Scan(&key, &name); err != nil {
			return nil, err
		}
		out[key] = append(out[key], name)
	}
	return out, rows.Err()
}

// episodeNamesMost: of a name that more episodes have than this ("Pilot", "Episode
// 1") only those of the best known series count.
const episodeNamesMost = 500

// episodeParentMatches returns the shows of the episodes that have exactly the
// name typed and that the viewer may see. The shows then pass the admission of
// shows beside those found by their own names.
func (c *Catalog) episodeParentMatches(ctx context.Context, query string, filters []core.Filter) ([]core.TitleSearchKey, error) {
	var episodes []core.Filter
	for _, filter := range filters {
		if filter.Type == core.TypeShow {
			filter.Type = core.TypeEpisode
			episodes = append(episodes, filter)
		}
	}
	if len(episodes) == 0 {
		return nil, nil
	}
	m, err := c.matchTitles(ctx, parseSearchQuery(query), []core.MediaType{core.TypeEpisode}, true, false)
	if err != nil {
		return nil, err
	}
	found, err := m.all(ctx)
	if err != nil || len(found) == 0 {
		return nil, err
	}
	if len(found) > episodeNamesMost {
		known := func(hit titleHit) int {
			if ord, ok := m.snapshot.Find(int64(m.key(hit).Parent().Parent())); ok {
				return m.snapshot.Rank(ord)
			}
			return m.snapshot.Rank(hit.ord)
		}
		found = slices.Clone(found)
		slices.SortStableFunc(found, func(a, b titleHit) int { return cmp.Compare(known(b), known(a)) })
		found = found[:episodeNamesMost]
		slices.SortFunc(found, func(a, b titleHit) int { return cmp.Compare(a.ord, b.ord) })
		m.hits = found
	}
	viewer, err := c.admissionOf(ctx, m, episodes)
	if err != nil {
		return nil, err
	}
	hits, err := c.allMatches(ctx, m, viewer)
	if err != nil || len(hits) == 0 {
		return nil, err
	}
	keys := make([]core.RatingKey, len(hits))
	for i, hit := range hits {
		keys[i] = m.key(hit)
	}
	in, bind := c.keyMembership("t.key", false, keys)
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), "SELECT DISTINCT t.show_key FROM catalog_titles t WHERE t.show_key<>0 AND "+in+" ORDER BY t.show_key", bind...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var shows []core.TitleSearchKey
	for rows.Next() {
		show := core.TitleSearchKey{NameRank: ExactTitleName, Score: 1}
		if err := rows.Scan(&show.Key); err != nil {
			return nil, err
		}
		shows = append(shows, show)
	}
	return shows, rows.Err()
}

// pagePrefix is how many titles from the first on a page needs, and one more.
func pagePrefix(offset, limit int) int {
	if limit <= 0 {
		return 0
	}
	return limit + min(max(0, offset), math.MaxInt-limit-1) + 1
}
