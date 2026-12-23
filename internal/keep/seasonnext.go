package keep

import (
	"cmp"
	"math"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// nextStep is the one rule for what a season's turn does next, from what a look
// found (seasonFacts) alone, in this order:
//
//  1. A torrent that is held and can have episodes that miss: they are bound to it.
//  2. A release of the stored lists: a lead, a job for one episode that gets it.
//     The others are bound to it once it is there, by 1.
//  3. A search, once the first episode without a release is due.
//
// Else it waits for a time, or for a change. Whether a lead or a search may start
// now is the household's question, not the season's: the turn asks it.

const (
	// seasonMisses is how many leads in a row may bring no copy before there is
	// none for missesRest.
	seasonMisses = 10
	missesRest   = 7 * 24 * time.Hour
	// releaseLeads is how many leads may find that a release is nothing for
	// their episode before it is nothing for the season.
	releaseLeads = 3
	// listFor is how long the turn goes by a stored list. The job ranks the
	// release again by the rules of then.
	listFor = 7 * 24 * time.Hour
	// listForPerson is how long a person's list is left to the person.
	listForPerson = 10 * time.Minute
	// nothingFor is how long it counts that a torrent has nothing for an episode,
	// as its reading or its lead found, and lostFor how long a release gets no
	// lead after one of which nobody can tell whether it sent.
	nothingFor = 7 * 24 * time.Hour
	lostFor    = 7 * 24 * time.Hour
)

// What a season waits for, or why it rests (keep_seasons.waits).
const (
	SeasonWaitsLead     = "lead"      // for its turn to get a release that it has found
	SeasonWaitsSearch   = "search"    // for its turn to be searched
	SeasonWaitsAdd      = "add"       // for a lead at work
	SeasonWaitsDue      = "due"       // for the time of the next search
	SeasonWaitsPerson   = "person"    // a person searched it just now, and may pick
	SeasonWaitsHeld     = "held"      // a torrent that is held could not be read
	SeasonWaitsAccount  = "account"   // no account takes what there is
	SeasonWaitsNoSource = "source"    // no source can be asked
	SeasonWaitsAddsOff  = "adds-off"  // nothing may be added
	SeasonWaitsSends    = "sends"     // too many leads in a row brought no copy
	SeasonWaitsRelease  = "release"   // it was searched often enough and nothing was found
	SeasonWaitsPin      = "pin"       // a pin chooses what is missing
	SeasonWaitsNothing  = "no-search" // its releases go by date, or it cannot be searched by season
	SeasonWaitsRetry    = "retry"     // it could not be read or written just now
)

// missingEpisode is an episode that the show keeps and wants, that is out, and
// that may be bound (Vacancy).
type missingEpisode struct {
	Vacancy
	number int // in the season
	wait   SeasonWait
	pinned bool
	// off is until when it gets no other lead: its last one ended for a reason of
	// its own.
	off    time.Time
	offers []seasonOffered // of the stored list, best first
	find   findable
}

// findable is whether a season search can be made for an episode. It is asked
// only when a search is next (Seasons.look).
type findable uint8

const (
	findsIt    findable = iota // it can, or nobody asked yet
	findsNot                   // it cannot
	findsLater                 // nobody can tell now
)

// seasonOffered is a release in the list of an episode.
type seasonOffered struct {
	pick      Pick
	step      int  // of its quality, higher is better
	pack      bool // it has more than the one episode
	onAccount bool // finished on an account when the list was made
}

// seasonFacts is what a look at a season found.
type seasonFacts struct {
	now     time.Time
	adds    bool // some account takes an add
	sources bool // some source is switched on
	missing []missingEpisode
	held    []string // the show's torrents that can have several episodes, by their hash
	leads   []seasonLead
	sends   []seasonSend
	reads   []seasonRead
	// Until when there is no lead: rests because too many in a row brought
	// nothing, paused because no account of the household takes anything, and
	// person because the season is left to a person who searched it.
	rests, paused, person time.Time
	// free is until when its searches so far keep one in the background from
	// starting (seasonStarts.free).
	free time.Time
}

type stepKind uint8

const (
	stepWait   stepKind = iota // until at, zero for a change
	stepBind                   // keeps to the torrent content
	stepLead                   // pick for episode, chosen for keeps
	stepSearch                 // for all that miss
)

type seasonMove struct {
	do      stepKind
	content string
	keeps   []int64
	episode Vacancy
	pick    Pick
	waits   string
	at      time.Time
}

// sent and read are what is known of a release; the zero value for nothing.
func (f seasonFacts) sent(content string) (none seasonSend) {
	for _, t := range f.sends {
		if t.Content == content {
			return t
		}
	}
	return none
}

func (f seasonFacts) read(content string) (none seasonRead) {
	for _, t := range f.reads {
		if t.Content == content {
			return t
		}
	}
	return none
}

func nextStep(f seasonFacts) seasonMove {
	if len(f.missing) == 0 {
		return seasonMove{}
	}
	wait := seasonMove{}
	until := func(at time.Time, why string) {
		if at.After(f.now) && (wait.at.IsZero() || at.Before(wait.at)) {
			wait.at, wait.waits = at, why
		}
	}

	// waitsFor are the held torrents that could not be read, for the episodes
	// that nobody can tell of whether they are in one.
	waitsFor := map[int64][]string{}
	for _, content := range f.held {
		t := f.read(content)
		var keeps []int64
		for _, e := range f.missing {
			if !t.lacks(e.KeepID, f.now) {
				keeps = append(keeps, e.KeepID)
			}
		}
		switch {
		case len(keeps) == 0:
		case t.Until <= ms(f.now) || t.Unclear == 0:
			return seasonMove{do: stepBind, content: content, keeps: keeps[:min(len(keeps), BindMost)]}
		case t.Unclear <= len(unclearWaits):
			until(fromMS(t.Until), SeasonWaitsHeld)
			for _, id := range keeps {
				waitsFor[id] = append(waitsFor[id], content)
			}
		}
	}

	// The episodes nothing is at work for.
	var open []missingEpisode
	pins := 0
	for _, e := range f.missing {
		switch {
		case e.pinned:
			pins++
		case slices.ContainsFunc(f.leads, func(l seasonLead) bool {
			return slices.Contains(l.Keeps, e.KeepID) || slices.ContainsFunc(e.offers, func(o seasonOffered) bool { return o.pick.Content == l.Content })
		}):
		case e.off.After(f.now):
			until(e.off, SeasonWaitsDue)
		default:
			open = append(open, e)
		}
	}
	rest := func(why string) seasonMove {
		if len(f.leads) > 0 {
			wait.waits = SeasonWaitsAdd
		} else if wait.at.IsZero() {
			wait.waits = why
		}
		return wait
	}
	switch {
	case len(open) == 0 && pins == len(f.missing):
		return rest(SeasonWaitsPin)
	case len(open) == 0:
		return rest(SeasonWaitsDue)
	case !f.adds:
		if wait = rest(SeasonWaitsAddsOff); len(f.leads) == 0 {
			wait.waits = SeasonWaitsAddsOff
		}
		return wait
	}
	for _, no := range []struct {
		until time.Time
		why   string
	}{{f.person, SeasonWaitsPerson}, {f.rests, SeasonWaitsSends}, {f.paused, SeasonWaitsAccount}} {
		if no.until.After(f.now) {
			until(no.until, no.why)
			return rest(no.why)
		}
	}

	var without []missingEpisode
	for i := range open {
		e := &open[i]
		e.offers = slices.DeleteFunc(slices.Clone(e.offers), func(o seasonOffered) bool {
			t := f.sent(o.pick.Content)
			if t.bars(e.KeepID, f.now) || f.read(o.pick.Content).lacks(e.KeepID, f.now) {
				return true
			}
			if at := fromMS(t.Until); at.After(f.now) {
				why := SeasonWaitsDue
				if t.Account {
					why = SeasonWaitsAccount
				}
				until(at, why)
				return true
			}
			// What may be in a torrent that is held is not got from another.
			in := waitsFor[e.KeepID]
			return len(in) > 0 && !slices.Contains(in, o.pick.Content)
		})
		if len(e.offers) == 0 && len(waitsFor[e.KeepID]) == 0 {
			without = append(without, *e)
		}
	}
	if step, ok := chooseLead(open); ok {
		return step
	}
	if len(f.leads) > 0 {
		return rest(SeasonWaitsAdd) // no search beside it: it would replace the lists
	}

	search := seasonMove{do: stepSearch, waits: SeasonWaitsSearch}
	why := ""
	for _, e := range without {
		at, ok := e.wait.Next()
		switch {
		case e.find == findsNot:
			why = cmp.Or(why, SeasonWaitsNothing)
		case !f.sources || e.wait.NoSource:
			why = SeasonWaitsNoSource
		case !ok:
			if why != SeasonWaitsNoSource {
				why = SeasonWaitsRelease
			}
		case at.After(f.now) && at.Equal(e.wait.Unasked):
			until(at, SeasonWaitsNoSource)
		case at.After(f.now):
			until(at, SeasonWaitsDue)
		case f.free.After(f.now):
			until(f.free, SeasonWaitsDue)
		case e.find == findsLater:
			until(f.now.Add(seasonRetry), SeasonWaitsRetry)
		default:
			search.keeps = append(search.keeps, e.KeepID)
		}
	}
	if len(search.keeps) > 0 {
		return search
	}
	return rest(cmp.Or(why, SeasonWaitsRelease))
}

// chooseLead chooses a release for the open episodes, each with those of its
// offers that may be taken now, and the episode whose job gets it. Once a pack is
// there every episode in it that still misses gets its file of it, also one that
// had something better listed. So there is one question for a pack: it goes first
// only if it is the best quality there is for at least two episodes and for at
// least half of those in it. Of several such packs one that is finished on an
// account comes first, for it costs no send, then the best quality, the most
// episodes it is best for, and the rank.
//
// Without one it is the best release for a single episode, of the first that has
// one. Last come the packs that are left: what is better than those is on its way.
func chooseLead(open []missingEpisode) (seasonMove, bool) {
	type group struct {
		step, rank  int   // rank: the sum of its places in the lists it is best in
		all, best   []int // of open
		pack, there bool
	}
	groups := map[string]*group{}
	var order []string
	// The offer of each torrent for each episode. Two sources can list it; the
	// higher step counts.
	offers := make([]map[string]seasonOffered, len(open))
	for i, e := range open {
		best := math.MinInt
		offers[i] = map[string]seasonOffered{}
		var listed []string
		for _, o := range e.offers {
			content := o.pick.Content
			had, again := offers[i][content]
			if !again {
				listed = append(listed, content)
			}
			if !again || o.step > had.step {
				offers[i][content] = o
			}
			if groups[content] == nil {
				groups[content] = &group{step: math.MinInt}
				order = append(order, content)
			}
			g := groups[content]
			g.pack, g.there, g.step = g.pack || o.pack, g.there || o.onAccount, max(g.step, o.step)
			best = max(best, o.step)
		}
		for n, content := range listed {
			g := groups[content]
			if g.all = append(g.all, i); offers[i][content].step == best {
				g.best, g.rank = append(g.best, i), g.rank+n
			}
		}
	}
	lead := func(content string, own int) (seasonMove, bool) {
		step := seasonMove{do: stepLead, waits: SeasonWaitsLead, content: content, episode: open[own].Vacancy, pick: offers[own][content].pick}
		for _, i := range groups[content].all {
			step.keeps = append(step.keeps, open[i].KeepID)
		}
		return step, true
	}
	var first *group
	var pack string
	for _, content := range order {
		g := groups[content]
		if !g.pack || len(g.best) < 2 || 2*len(g.best) < len(g.all) {
			continue
		}
		// Equal ones stay in the order of the lists.
		if first == nil || cmp.Or(cmp.Compare(store.BoolInt(first.there), store.BoolInt(g.there)), cmp.Compare(first.step, g.step),
			cmp.Compare(len(first.best), len(g.best)), cmp.Compare(g.rank, first.rank)) < 0 {
			first, pack = g, content
		}
	}
	if first != nil {
		return lead(pack, first.best[0])
	}
	for _, packs := range []bool{false, true} {
		for i, e := range open {
			for _, o := range e.offers {
				if g := groups[o.pick.Content]; g.pack == packs && slices.Contains(g.best, i) {
					return lead(o.pick.Content, i)
				}
			}
		}
	}
	return seasonMove{}, false // nobody has an offer
}

// unclearWaits is how long a held torrent is not read again after a reading that
// could not tell what is in it, the first, the second and the third time in a
// row. After the next it is nothingFor, and the episodes do not wait for it.
var unclearWaits = []time.Duration{10 * time.Minute, time.Hour, 6 * time.Hour}

// send is the entry of a release, a new one if there is none.
func (st *seasonState) send(content string) *seasonSend {
	i := slices.IndexFunc(st.sends, func(t seasonSend) bool { return t.Content == content })
	if i < 0 {
		i = len(st.sends)
		st.sends = append(st.sends, seasonSend{Content: content})
	}
	return &st.sends[i]
}

// settle sees to the leads that are over, by their jobs; nil for one that is gone.
func (st *seasonState) settle(over map[int64]*Job, now time.Time) {
	st.leads = slices.DeleteFunc(st.leads, func(l seasonLead) bool {
		job, over := over[l.Job]
		if !over {
			return false
		}
		var j Job
		if job != nil {
			j = *job
		}
		own := j.Kind == JobSeason // else it went with its keep, or is a person's now
		switch {
		case own && j.Status == JobDone:
			st.took = true
			return true
		case own && j.noAccount():
			st.full = true
		default:
			st.misses++
		}
		switch what, until := j.SeasonEnd(); {
		case what == EndRelease:
			st.send(l.Content).Refused = true
		case what == EndAccount:
			t := st.send(l.Content)
			t.Until, t.Account = ms(until), true
		case what == EndEpisode:
			t := st.send(l.Content)
			if t.KeepsUntil <= ms(now) {
				t.Keeps = nil
			}
			t.Keeps, t.KeepsUntil = append(t.Keeps, j.KeepID), ms(now.Add(nothingFor))
		case !own || j.Sent():
			// Nobody can tell what became of a send.
			t := st.send(l.Content)
			t.Until, t.Account = ms(now.Add(lostFor)), false
		}
		return true
	})
	st.sends = slices.DeleteFunc(st.sends, func(t seasonSend) bool { return !t.says(now) })
}

// count goes by the titles that miss now and those that have a copy: once one
// that missed has a copy, or another misses, the leads before that count no
// more. Too many of them in a row end the leads for a time. all are the season's
// kept titles. By their keys: a show that is kept again has other keeps.
func (st *seasonState) count(missing, held, all []int64, now time.Time) {
	in := func(of []int64) func(int64) bool { return func(key int64) bool { return slices.Contains(of, key) } }
	known := in(st.known)
	if slices.ContainsFunc(held, known) || slices.ContainsFunc(missing, func(key int64) bool { return !known(key) }) || !st.rests.IsZero() && !st.rests.After(now) {
		st.misses, st.rests = 0, time.Time{}
	}
	if st.misses >= seasonMisses && st.rests.IsZero() {
		st.rests = now.Add(missesRest)
	}
	// One that is not missing for the moment, as while its job is at work, stays.
	st.known = slices.DeleteFunc(st.known, func(key int64) bool { return in(held)(key) || !in(all)(key) || in(missing)(key) })
	st.known = append(st.known, missing...)
	slices.Sort(st.known)
}

// noteRead notes what the reading of a held torrent for the episodes keeps said,
// or that it failed. gone are those that may not be bound any more, of which it
// says nothing.
func (st *seasonState) noteRead(content string, keeps []int64, got map[int64]Filled, failed bool, gone []int64, now time.Time) {
	i := slices.IndexFunc(st.reads, func(t seasonRead) bool { return t.Content == content })
	if i < 0 {
		i = len(st.reads)
		st.reads = append(st.reads, seasonRead{Content: content})
	}
	t := &st.reads[i]
	if t.Until <= ms(now) {
		t.Useless, t.Keeps, t.Until = false, nil, ms(now.Add(nothingFor))
	}
	unclear := failed
	for _, id := range keeps {
		switch f := got[id]; {
		case failed || f == FilledBound:
		case f == FilledUseless:
			t.Useless = true
		case f == FilledUnclear:
			unclear = true
		case !slices.Contains(gone, id) && !slices.Contains(t.Keeps, id): // absent, or its rules do not take it
			t.Keeps = append(t.Keeps, id)
		}
	}
	if !unclear {
		t.Unclear = 0
		return
	}
	wait := nothingFor
	if t.Unclear < len(unclearWaits) {
		wait = unclearWaits[t.Unclear]
	}
	t.Unclear, t.Until = t.Unclear+1, ms(now.Add(wait))
}

// noAccount reports that a season's job ended because no account took an add of
// anything, not only of its release.
func (j Job) noAccount() bool {
	a, _ := j.LastAttempt()
	return a.Outcome == "account-full" || a.Outcome == "no-account"
}
