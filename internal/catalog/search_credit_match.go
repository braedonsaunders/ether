package catalog

import (
	"cmp"
	"context"
	"encoding/json"
	"math"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/searchfile"
	"github.com/braedonsaunders/ether/internal/store"
)

// Titles by the people in them. The people come from the index of names
// (people_search.go), their credits from the index of credits, and what ranks a
// title is in memory, so a filmography is ranked without reading its titles.
// Only the place in the cast list is a read for each title; it is read for the
// titles that can be on the page.

// creditMatch is a title by one of the people found.
type creditMatch struct {
	ord    uint32
	person int // place among the people found
	id     int64
	tier   personMatchTier
	kinds  []creditRole
	most   float64 // the score if every place in the cast is the best one
	score  float64
	placed bool    // score is known
	gain   float64 // what it has more because somebody has watched the title
	sure   bool    // or, without this, may have at most
}

type creditRole struct{ kind, role string }

// creditMatches are the titles of the people that a query names.
type creditMatches struct {
	snapshot *searchfile.Snapshot
	hits     []creditMatch // in key order
}

func (c *creditMatches) ords() []uint32 {
	if c == nil {
		return nil
	}
	out := make([]uint32, len(c.hits))
	for i, hit := range c.hits {
		out[i] = hit.ord
	}
	return out
}

func (m *creditMatch) scored(s *searchfile.Snapshot, weight float64) float64 {
	base, scale, penalty, _ := personSearchBand(m.tier)
	prior := float64(s.Rank(m.ord)) / 1000
	return base + scale*weight*(0.30+7*prior) - float64(m.person)*penalty
}

// matchCredits finds the people that query names and their titles. year is set
// when the people were found without the year the query ends in: then their
// titles of that year count, if there are any. inFull keeps to people of exactly
// that name, one step in an index.
func (c *Catalog) matchCredits(ctx context.Context, m *titleMatches, query string, types []core.MediaType, inFull bool) (_ *creditMatches, year int, err error) {
	began := time.Now()
	defer func() { m.cost.people += time.Since(began) }()
	var kinds searchfile.Kind
	for _, typ := range types {
		kinds |= searchKinds[string(typ)] & (searchfile.Movie | searchfile.Show | searchfile.Episode)
	}
	if kinds == 0 {
		return nil, 0, nil
	}
	sq := parseSearchQuery(query)
	find := func(sq searchQuery) ([]scoredPersonMatch, error) {
		if inFull {
			return c.peopleOfThatName(ctx, sq)
		}
		return c.peopleSearchMatches(ctx, sq, false)
	}
	people, err := find(sq)
	if err == nil && len(people) == 0 && sq.yearless != nil {
		people, err = find(*sq.yearless)
		year = sq.year
	}
	if err != nil || len(people) == 0 {
		return nil, 0, err
	}
	out := &creditMatches{snapshot: m.snapshot}
	found := map[uint32]int{}
	for i, person := range people {
		// A partial name ("star" inside "Starr") adds only its best match.
		if i == maxPeopleForTitles || i != 0 && (!person.exactOrNear() || !people[0].exactOrNear()) {
			break
		}
		most := secondaryPersonCreditCap
		if i == 0 && person.exactOrNear() {
			most = primaryPersonCreditCap
		}
		credits, err := c.searchPersonCredits(ctx, m.snapshot, person.TMDB, kinds, most)
		if err != nil {
			return nil, 0, err
		}
		for _, credit := range credits {
			credit.person, credit.id, credit.tier = i, person.TMDB, person.tier
			if _, had := found[credit.ord]; had {
				// The people come strongest first.
				continue
			}
			found[credit.ord] = len(out.hits)
			weight := 0.0
			for _, role := range credit.kinds {
				weight = max(weight, creditRoleWeight(role.kind, 0, role.role))
			}
			credit.most = credit.scored(m.snapshot, weight)
			out.hits = append(out.hits, credit)
		}
	}
	slices.SortFunc(out.hits, func(a, b creditMatch) int { return cmp.Compare(a.ord, b.ord) })
	return out, year, nil
}

// searchPersonCredits reads a person's credits from their index, which holds all it
// needs, and keeps the first most titles.
func (c *Catalog) searchPersonCredits(ctx context.Context, s *searchfile.Snapshot, person int64, kinds searchfile.Kind, most int) ([]creditMatch, error) {
	db := c.metadataReader(ctx)
	rows, err := store.QueryRead(ctx, db, store.PlanOnce(db, `SELECT key,kind,role FROM catalog_credits WHERE person_tmdb=?`), person)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	at := map[uint32]int{}
	var out []creditMatch
	for rows.Next() {
		var key int64
		var role creditRole
		if err := rows.Scan(&key, &role.kind, &role.role); err != nil {
			return nil, err
		}
		ord, ok := s.Find(key)
		if !ok || s.Kind(ord)&kinds == 0 {
			continue
		}
		i, had := at[ord]
		if !had {
			i = len(out)
			at[ord] = i
			out = append(out, creditMatch{ord: ord})
		}
		out[i].kinds = append(out[i].kinds, role)
	}
	slices.SortFunc(out, func(a, b creditMatch) int { return cmp.Compare(a.ord, b.ord) })
	return out[:min(len(out), most)], rows.Err()
}

// placeCredits reads the places in the cast of some titles and gives them their
// scores.
func (c *Catalog) placeCredits(ctx context.Context, m *creditMatches, hits []*creditMatch) error {
	type place struct{ Key, Person int64 }
	ask := make([]place, 0, len(hits))
	at := map[place]*creditMatch{}
	for _, hit := range hits {
		p := place{m.snapshot.Key(hit.ord), hit.id}
		at[p] = hit
		ask = append(ask, p)
	}
	if len(ask) == 0 {
		return nil
	}
	raw, err := json.Marshal(ask)
	if err != nil {
		return err
	}
	statement := `SELECT cr.key,cr.person_tmdb,cr.kind,cr.ord,cr.role FROM json_each(?) r CROSS JOIN catalog_credits cr
		WHERE cr.key=r.value->>'Key' AND cr.person_tmdb=r.value->>'Person'`
	if store.DialectOf(c.db) == store.Postgres {
		statement = `SELECT cr.key,cr.person_tmdb,cr.kind,cr.ord,cr.role FROM json_array_elements(CAST(? AS JSON)) r(value)
			CROSS JOIN LATERAL (SELECT * FROM catalog_credits WHERE key=CAST(r.value->>'Key' AS BIGINT) AND person_tmdb=CAST(r.value->>'Person' AS BIGINT) OFFSET 0) cr`
	}
	db := c.metadataReader(ctx)
	rows, err := store.QueryRead(ctx, db, store.PlanOnce(db, statement), string(raw))
	if err != nil {
		return err
	}
	defer rows.Close()
	weights := map[*creditMatch]float64{}
	for rows.Next() {
		var p place
		var ord int64
		var kind, role string
		if err := rows.Scan(&p.Key, &p.Person, &kind, &ord, &role); err != nil {
			return err
		}
		if hit := at[p]; hit != nil {
			weights[hit] = max(weights[hit], creditRoleWeight(kind, ord, role))
		}
	}
	for _, hit := range hits {
		hit.score, hit.placed = hit.scored(m.snapshot, weights[hit]), true
	}
	return rows.Err()
}

// creditAffinity is the most that a title somebody has watched gains among the
// credits (storedSearchScored).
const creditAffinity = 0.0006

func watchedGain(affinity int) float64 {
	switch affinity {
	case core.AffinityViewer:
		return creditAffinity
	case core.AffinityServer:
		return creditAffinity / 2
	}
	return 0
}

// reach is the score on a page that a credit with score has at least, and at most
// (joinCredits).
func (m *creditMatch) reach(score float64) (least, most float64) {
	_, _, _, ceiling := personSearchBand(m.tier)
	if most = min(score+m.gain, ceiling); m.sure {
		return most, most
	}
	return min(score, ceiling), most
}

// firstCredits returns the titles by people that can be among the first prefix of a page,
// or all with prefix 0, and whose score can reach floor. out tells of titles the viewer
// certainly may not see, and admit asks the database about others.
//
// To ask is the dearest: it takes a title's row, and what the rules of a child read beside
// it. The place in the cast is one read, and with it the score is known. So the places are
// read first, until it is certain which titles would be the first ones if the viewer may see
// them all, and only these are asked about. For each one that is hidden another one follows.
// watched gives what some titles gain because somebody has watched them. Without it each may
// gain the most.
func (c *Catalog) firstCredits(ctx context.Context, m *creditMatches, prefix int, floor float64, watched func([]*creditMatch), out func(uint32) bool, admit func([]uint32, func(uint32)) error) ([]creditMatch, error) {
	if m == nil || len(m.hits) == 0 {
		return nil, nil
	}
	waiting := make([]*creditMatch, 0, len(m.hits))
	for i := range m.hits {
		if !out(m.hits[i].ord) {
			m.hits[i].gain, m.hits[i].sure = creditAffinity, false
			waiting = append(waiting, &m.hits[i])
		}
	}
	slices.SortStableFunc(waiting, func(a, b *creditMatch) int { return cmp.Compare(b.most, a.most) })
	width := len(waiting)
	if prefix > 0 {
		width = prefix + matchWindowSlack
	}
	var placed []*creditMatch // not asked about yet
	var found []creditMatch
	// bar is the score to beat for the first prefix, as long as nobody of placed is hidden.
	bar := func() float64 {
		if prefix <= 0 || len(found)+len(placed) < prefix {
			return floor
		}
		scores := make([]float64, 0, len(found)+len(placed))
		for i := range found {
			least, _ := found[i].reach(found[i].score)
			scores = append(scores, least)
		}
		for _, hit := range placed {
			least, _ := hit.reach(hit.score)
			scores = append(scores, least)
		}
		slices.Sort(scores)
		return max(floor, scores[len(scores)-prefix])
	}
	// take moves those of from whose score can reach the bar, at most n, to the result.
	take := func(from *[]*creditMatch, n int, score func(*creditMatch) float64) (taken []*creditMatch) {
		least := bar()
		*from = slices.DeleteFunc(*from, func(hit *creditMatch) bool {
			_, most := hit.reach(score(hit))
			if most < least || len(taken) == n {
				return false
			}
			taken = append(taken, hit)
			return true
		})
		return taken
	}
	for {
		next := take(&waiting, width, func(hit *creditMatch) float64 { return hit.most })
		if len(next) > 0 {
			if err := c.placeCredits(ctx, m, slices.DeleteFunc(slices.Clone(next), func(hit *creditMatch) bool { return hit.placed })); err != nil {
				return nil, err
			}
			placed = append(placed, next...)
			if prefix > 0 {
				width = creditsNextAtOnce
			}
			continue
		}
		ask := take(&placed, len(placed), func(hit *creditMatch) float64 { return hit.score })
		if len(ask) == 0 {
			return found, nil
		}
		if unknown := slices.DeleteFunc(slices.Clone(ask), func(hit *creditMatch) bool { return hit.sure }); watched != nil && len(unknown) > 0 {
			watched(unknown)
			placed = append(placed, ask...)
			continue
		}
		admitted := map[uint32]bool{}
		ords := make([]uint32, len(ask))
		for i, hit := range ask {
			ords[i] = hit.ord
		}
		if err := admit(ords, func(ord uint32) { admitted[ord] = true }); err != nil {
			return nil, err
		}
		for _, hit := range ask {
			if admitted[hit.ord] {
				found = append(found, *hit)
			}
		}
	}
}

// creditsNextAtOnce is how many places are read at once after the first page of them: the
// fewer, the fewer in vain.
const creditsNextAtOnce = 16

// creditSource gives credits to a statement as credit_ranks.
func (c *Catalog) creditSource(m *creditMatches, hits []creditMatch) (string, []any, error) {
	rows := make([][4]any, len(hits))
	for i, hit := range hits {
		_, _, _, ceiling := personSearchBand(hit.tier)
		score := hit.score
		if math.IsNaN(score) {
			score = 0
		}
		rows[i] = [4]any{m.snapshot.Key(hit.ord), score, int(hit.tier), ceiling}
	}
	raw, err := json.Marshal(rows)
	if err != nil {
		return "", nil, err
	}
	source := "SELECT value->>0 AS key,0 AS name_rank,value->>1 AS score,value->>2 AS tier,value->>3 AS ceiling FROM json_each(?)"
	if store.DialectOf(c.db) == store.Postgres {
		source = "SELECT CAST(value->>0 AS BIGINT) AS key,0 AS name_rank,CAST(value->>1 AS DOUBLE PRECISION) AS score,CAST(value->>2 AS INTEGER) AS tier,CAST(value->>3 AS DOUBLE PRECISION) AS ceiling FROM json_array_elements(CAST(? AS JSON))"
	}
	return "credit_ranks AS (" + source + ")", []any{string(raw)}, nil
}

// ofYear keeps the credits of year if the viewer may see one of them.
func (m *creditMatches) ofYear(year int, admit func([]uint32, func(uint32)) error) error {
	if m == nil || year == 0 {
		return nil
	}
	var of []creditMatch
	for _, hit := range m.hits {
		if m.snapshot.Year(hit.ord) == year {
			of = append(of, hit)
		}
	}
	found := false
	if err := admit((&creditMatches{hits: of}).ords(), func(uint32) { found = true }); err != nil {
		return err
	}
	if found {
		m.hits = of
	}
	return nil
}

// creditFloor is the score that a title by its people has to reach to be on a
// page that found, the first titles by name, would fill.
func creditFloor(found []core.TitleSearchKey, window int) float64 {
	if window <= 0 || len(found) < window {
		return 0
	}
	last := found[window-1]
	if sameNameGroup(last.NameRank) {
		return math.Inf(1)
	}
	return last.Score
}

// joinCredits makes one list of titles found by name and titles by their people.
// watched says which of these somebody has watched (core.SearchAffinity).
func (m *titleMatches) joinCredits(found []core.TitleSearchKey, people []creditMatch, watched map[core.RatingKey]int) []rootSearchRank {
	ranks := make([]rootSearchRank, 0, len(found)+len(people))
	at := make(map[core.RatingKey]int, len(found))
	for _, row := range found {
		at[row.Key] = len(ranks)
		ranks = append(ranks, rootSearchRank{key: row.Key, nameRank: row.NameRank, score: row.Score})
	}
	for _, credit := range people {
		_, _, _, ceiling := personSearchBand(credit.tier)
		key, score := core.RatingKey(m.snapshot.Key(credit.ord)), credit.score
		score += watchedGain(watched[key])
		score = min(score, ceiling)
		if i, ok := at[key]; ok {
			ranks[i].score = max(ranks[i].score, score)
			continue
		}
		ranks = append(ranks, rootSearchRank{key: key, score: score, popularity: float64(m.snapshot.Rank(credit.ord))})
	}
	return ranks
}

// stillSeen leaves out what the viewer may no longer see.
func (c *Catalog) stillSeen(ctx context.Context, viewer *admission, ranks []rootSearchRank) ([]rootSearchRank, error) {
	s := viewer.m.snapshot
	ords := make([]uint32, 0, len(ranks))
	for _, row := range ranks {
		if ord, ok := s.Find(int64(row.key)); ok {
			ords = append(ords, ord)
		}
	}
	seen := newTitleSet(s.Len())
	if err := viewer.ask(ctx, ords, seen.add); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(ranks, func(row rootSearchRank) bool {
		ord, ok := s.Find(int64(row.key))
		return !ok || !seen.has(ord)
	}), nil
}
