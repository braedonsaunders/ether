package collections

import (
	"context"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
)

// windowed reports a collection whose first members can be told without the others: its
// viewer's rules take members out one by one, and nothing puts them in another order.
func windowed(sp core.CollectionSpec) bool {
	_, dynamic := etherSource(sp)
	return !dynamic && !includesFuture(sp) && sp.Sort != "personal" && !rotatingCollection(sp)
}

// beginning is the part of a collection's members that has been read. A list of a genre
// or a studio stands in no table, and of a common genre only the first ones are read.
type beginning struct {
	row   *specRow
	set   *memberSet
	facet string
	whole bool // set has all of them
}

func (s *Service) openBeginning(ctx context.Context, row *specRow, n int) (w beginning, err error) {
	w.row, w.whole = row, true
	if facet, ok := localFacetSpec(row.spec); ok {
		w.facet = facet
		keys, whole, err := s.firstFacetMembers(ctx, facet, n)
		w.whole = whole
		w.set = s.newMemberSet(row.spec, keys, nil, s.now(), row.changedAt, "local-facet")
		return w, err
	}
	w.set, err = s.membersFor(ctx, row, true)
	return w, err
}

// firstMembers returns the first limit members that are the viewer's, in the order and
// under the limit of serve, and whether these are all. keep, if set, takes others out.
func (s *Service) firstMembers(ctx context.Context, w *beginning, user *core.User, limit int, keep func([]core.RatingKey) []core.RatingKey) (keys []core.RatingKey, whole bool, err error) {
	keys, whole, err = s.membersOf(ctx, w, user, limit, keep)
	if err != nil || w.whole || whole || len(keys) == limit {
		return keys, whole, err
	}
	// Too few of those are theirs. The whole list is read once, never in steps.
	all, err := s.facetMembers(ctx, w.facet)
	if err != nil {
		return nil, false, err
	}
	w.set, w.whole = s.newMemberSet(w.row.spec, all, nil, s.now(), w.row.changedAt, "local-facet"), true
	return s.membersOf(ctx, w, user, limit, keep)
}

// membersOf is firstMembers for what is read of them.
func (s *Service) membersOf(ctx context.Context, w *beginning, user *core.User, limit int, keep func([]core.RatingKey) []core.RatingKey) (keys []core.RatingKey, whole bool, err error) {
	most := w.row.spec.Limit // of the members that the viewer may see
	served := 0
	for from, n := 0, 2*limit; ; from, n = n, 4*n {
		part := w.set.keys[min(from, len(w.set.keys)):min(n, len(w.set.keys))]
		snap, err := s.snapshotForServe(ctx, part, false)
		if err != nil {
			return nil, false, err
		}
		present := make([]core.RatingKey, 0, len(part))
		for _, key := range part {
			if snap.entries[key] != nil {
				present = append(present, key)
			}
		}
		theirs := s.filterForUserWithStatuses(ctx, present, w.set.personalRules(), user, snap, nil, false)
		if most > 0 && served+len(theirs) >= most {
			theirs, whole = theirs[:most-served], true
		}
		served += len(theirs)
		if keep != nil {
			theirs = keep(theirs)
		}
		keys = append(keys, theirs...)
		read := n >= len(w.set.keys)
		whole = whole || w.whole && read
		if len(keys) > limit {
			return keys[:limit], false, nil
		}
		if whole || read || len(keys) == limit {
			return keys, whole, nil
		}
	}
}

// CollectionSelectionWindows reads the first limit titles of several collections, as
// CollectionSelectionRows has them, without the rest: a row of Home shows a dozen of what
// can be thousands. The reads are shared. A collection whose beginning can't be told
// without the rest is not in the result.
func (s *Service) CollectionSelectionWindows(ctx context.Context, user *core.User, keys []core.RatingKey, limit int) (map[core.RatingKey]core.CollectionWindow, error) {
	type asked struct {
		key     core.RatingKey
		section core.MediaType
		window  beginning
		first   []core.RatingKey
		whole   bool
	}
	var want []*asked
	var ids []int64
	for _, key := range keys {
		if key.Kind() != core.KindSmart || key.IsEphemeral() {
			continue
		}
		base, section := s.collectionSection(ctx, key)
		want = append(want, &asked{key: key, section: section, window: beginning{}})
		ids = append(ids, base.TMDB())
	}
	rows, err := s.rowsByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	var stored []*specRow
	theirs := want[:0]
	for i, a := range want {
		row := rows[ids[i]]
		if row == nil || !visible(row, user) || !windowed(row.spec) || a.section != "" && row.spec.MediaType != MediaMixed {
			continue
		}
		a.window.row = row
		stored = append(stored, row)
		theirs = append(theirs, a)
	}
	if err := s.preloadMembers(ctx, stored); err != nil {
		return nil, err
	}
	if err := s.noteFirstMembers(ctx, stored, 2*limit); err != nil {
		return nil, err
	}
	var beginnings []core.RatingKey
	for _, a := range theirs {
		if a.window, err = s.openBeginning(ctx, a.window.row, 2*limit); err != nil {
			return nil, err
		}
		beginnings = append(beginnings, a.window.set.keys[:min(2*limit, len(a.window.set.keys))]...)
	}
	if s.servedEntries(ctx, false) != nil {
		// firstMembers finds them read.
		if _, err := s.snapshotForServe(ctx, uniqueKeys(beginnings), false); err != nil {
			return nil, err
		}
	}
	var shown []core.RatingKey
	for _, a := range theirs {
		var keep func([]core.RatingKey) []core.RatingKey
		if a.section != "" {
			keep = func(keys []core.RatingKey) []core.RatingKey { return s.sectionKeysFor(ctx, keys, a.section) }
		}
		if a.first, a.whole, err = s.firstMembers(ctx, &a.window, user, limit, keep); err != nil {
			return nil, err
		}
		shown = append(shown, a.first...)
	}
	titles, err := s.serveMemberTitles(ctx, uniqueKeys(shown), false)
	if err != nil {
		return nil, err
	}
	byKey := make(map[core.RatingKey]core.Title, len(titles))
	for _, title := range titles {
		byKey[title.Key] = title
	}
	out := make(map[core.RatingKey]core.CollectionWindow, len(theirs))
	for _, a := range theirs {
		items := make([]core.Title, 0, len(a.first))
		for _, key := range a.first {
			if title, ok := byKey[key]; ok {
				items = append(items, title)
			}
		}
		out[a.key] = core.CollectionWindow{Items: items, Whole: a.whole}
	}
	return out, nil
}

// provenMembers is how many of the first members are looked at for the titles of a row.
const provenMembers = 60

// presenceMembers is how many of the first titles of a genre are looked at for one that is
// the viewer's.
const presenceMembers = 60

// firstOfFacets returns the first title of each genre that is the viewer's, or none.
func (s *Service) firstOfFacets(ctx context.Context, rows []*specRow, user *core.User, section core.MediaType) ([][]core.RatingKey, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	if !reqmemo.Active(ctx) {
		ctx = reqmemo.With(ctx) // the questions are shared
	}
	windows, err := s.openFirst(ctx, rows, presenceMembers)
	if err != nil {
		return nil, err
	}
	var keep func([]core.RatingKey) []core.RatingKey
	if section != "" {
		keep = func(keys []core.RatingKey) []core.RatingKey { return s.sectionKeysFor(ctx, keys, section) }
	}
	out := make([][]core.RatingKey, len(rows))
	for i := range rows {
		if out[i], _, err = s.firstMembers(ctx, &windows[i], user, 1, keep); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// openFirst opens the beginnings of several collections with one question for each kind of
// read, and has the first n titles of each ready.
func (s *Service) openFirst(ctx context.Context, rows []*specRow, n int) ([]beginning, error) {
	if err := s.noteFirstMembers(ctx, rows, n); err != nil {
		return nil, err
	}
	windows := make([]beginning, len(rows))
	var first []core.RatingKey
	for i, row := range rows {
		var err error
		if windows[i], err = s.openBeginning(ctx, row, n); err != nil {
			return nil, err
		}
		first = append(first, windows[i].set.keys[:min(n, len(windows[i].set.keys))]...)
	}
	if s.servedEntries(ctx, false) == nil {
		return windows, nil
	}
	_, err := s.snapshotForServe(ctx, uniqueKeys(first), false)
	return windows, err
}

// provenByTheFirst returns those of the collections whose asked titles are all among the first
// members that the viewer has. What that takes is read at once for all of them. The others need
// their whole list: a title has left them, or is further down, or their beginning can't be told.
func (s *Service) provenByTheFirst(ctx context.Context, user *core.User, rows map[int64]*specRow, keys []core.RatingKey, want map[core.RatingKey][]core.RatingKey, scanLimit int) (map[core.RatingKey]bool, error) {
	if scanLimit < provenMembers {
		return nil, nil
	}
	type asked struct {
		key     core.RatingKey
		row     *specRow
		section core.MediaType
	}
	var asks []asked
	var first, stored []*specRow
	for _, key := range keys {
		base, section := s.collectionSection(ctx, key)
		if key.IsEphemeral() || base.Kind() != core.KindSmart {
			continue
		}
		row := rows[base.TMDB()]
		if row == nil || !visible(row, user) || !provable(row, want[key]) || section != "" && (row.spec.MediaType != MediaMixed || !typeMatches(row.spec, section)) {
			continue
		}
		asks = append(asks, asked{key, row, section})
		if persistedNativeMembers(row) {
			stored = append(stored, row)
		}
	}
	if len(asks) == 0 {
		return nil, nil
	}
	if !reqmemo.Active(ctx) {
		ctx = reqmemo.With(ctx) // the questions are shared
	}
	if err := s.preloadMembers(ctx, stored); err != nil {
		return nil, err
	}
	asks = slices.DeleteFunc(asks, func(a asked) bool {
		if !persistedNativeMembers(a.row) {
			return false
		}
		// A short list is read whole with the others, and says how many it has.
		members, err := s.membersFor(ctx, a.row, true)
		return err != nil || len(members.keys) <= 2*provenMembers
	})
	for _, a := range asks {
		if !slices.Contains(first, a.row) {
			first = append(first, a.row)
		}
	}
	if len(first) > 1 {
		if _, err := s.openFirst(ctx, first, 2*provenMembers); err != nil {
			return nil, err
		}
	}
	proven := make(map[core.RatingKey]bool, len(asks))
	for _, a := range asks {
		proven[a.key] = s.amongTheFirst(ctx, a.row, user, a.section, want[a.key])
	}
	return proven, nil
}

func provable(row *specRow, titles []core.RatingKey) bool {
	_, facet := localFacetSpec(row.spec)
	return (facet || persistedNativeMembers(row)) && windowed(row.spec) && len(titles) > 0 && len(titles) <= provenMembers
}

// amongTheFirst reports whether all of these titles are among the first members that the
// viewer has of a collection, which is where the rows of a page come from. When it says no,
// only the whole list can tell.
func (s *Service) amongTheFirst(ctx context.Context, row *specRow, user *core.User, section core.MediaType, titles []core.RatingKey) bool {
	if !provable(row, titles) {
		return false
	}
	w, err := s.openBeginning(ctx, row, 2*provenMembers)
	if err != nil {
		return false
	}
	var keep func([]core.RatingKey) []core.RatingKey
	if section != "" {
		keep = func(keys []core.RatingKey) []core.RatingKey { return s.sectionKeysFor(ctx, keys, section) }
	}
	first, _, err := s.firstMembers(ctx, &w, user, provenMembers, keep)
	return err == nil && !slices.ContainsFunc(titles, func(key core.RatingKey) bool { return !slices.Contains(first, key) })
}

func uniqueKeys(keys []core.RatingKey) []core.RatingKey {
	seen := make(map[core.RatingKey]bool, len(keys))
	out := make([]core.RatingKey, 0, len(keys))
	for _, key := range keys {
		if !seen[key] {
			seen[key] = true
			out = append(out, key)
		}
	}
	return out
}
