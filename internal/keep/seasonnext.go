package keep

import (
	"cmp"
	"maps"
	"slices"
	"time"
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
	// seasonSends is how many sends a season has since something last changed
	// (seasonFacts.since).
	seasonSends = 10
	// releaseLeads is how many leads may find that a release is nothing for
	// their episode before it is nothing for the season.
	releaseLeads = 3
	// listFor is how long the turn goes by a stored list. The job ranks the
	// release again by the rules of then.
	listFor = 7 * 24 * time.Hour
	// listForPerson is how long a person's list is left to the person.
	listForPerson = 10 * time.Minute
	// keepsFor is how long a torrent is not looked at again for an episode it is
	// nothing for.
	keepsFor = 7 * 24 * time.Hour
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
	SeasonWaitsSends    = "sends"     // its sends are spent
	SeasonWaitsRelease  = "release"   // it was searched often enough and nothing was found
	SeasonWaitsPin      = "pin"       // a pin chooses what is missing
	SeasonWaitsNothing  = "no-search" // its releases go by date, or it cannot be searched by season
)

// missingEpisode is an episode that the show keeps and wants, that is out, and
// that may be bound (Vacancy).
type missingEpisode struct {
	Vacancy
	number int // in the season
	wait   SeasonWait
	pinned bool
	offers []seasonOffered // of the stored list, best first
}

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
	missing []missingEpisode
	held    []string // the show's torrents that can have several episodes, by their hash
	leads   []seasonLead
	tried   []seasonTried
	// since is when a person last changed what the show wants, a copy of the
	// season was last bound, or the newest missing episode came out: sends before
	// that do not count.
	since time.Time
	// person is until when the season is left to a person who searched it.
	person time.Time
	// free is until when its searches so far keep one in the background from
	// starting (seasonStarts.free).
	free   time.Time
	edited time.Time
	// accounts is when the household's accounts were last changed. What no account
	// took before that is asked for again.
	accounts time.Time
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

// of is what was tried of a release; the zero value for one never tried.
func (f seasonFacts) of(content string) seasonTried {
	for _, t := range f.tried {
		if t.Content == content {
			return t
		}
	}
	return seasonTried{}
}

// counts reports whether what t says of episodes and of a held torrent still does.
func (f seasonFacts) counts(t seasonTried) bool {
	return t.At >= ms(f.edited) && f.now.Sub(fromMS(t.At)) < keepsFor
}

// until is until when the release is not asked for again.
func (f seasonFacts) until(t seasonTried) time.Time {
	if t.Accounts && t.At < ms(f.accounts) {
		return time.Time{}
	}
	return fromMS(t.Until)
}

// nothingFor reports whether the release is known to be nothing for the episode.
func (f seasonFacts) nothingFor(t seasonTried, keep int64) bool {
	return t.End == EndRelease || f.counts(t) && (t.Ends >= releaseLeads || slices.Contains(t.Keeps, keep))
}

func (f seasonFacts) sent() (n int) {
	after := func(at int64) {
		if at > ms(f.since) {
			n++
		}
	}
	for _, l := range f.leads {
		after(l.Made)
	}
	for _, t := range f.tried {
		for _, at := range t.Sent {
			after(at)
		}
	}
	return n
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
		t := f.of(content)
		var keeps []int64
		for _, e := range f.missing {
			if !f.nothingFor(t, e.KeepID) {
				keeps = append(keeps, e.KeepID)
			}
		}
		switch {
		case len(keeps) == 0:
		case !f.counts(t) || t.Again <= ms(f.now):
			return seasonMove{do: stepBind, content: content, keeps: keeps[:min(len(keeps), BindMost)]}
		case t.Unclear <= len(unclearWaits):
			until(fromMS(t.Again), SeasonWaitsHeld)
			for _, id := range keeps {
				waitsFor[id] = append(waitsFor[id], content)
			}
		}
	}

	// The episodes nothing is at work for.
	var open []missingEpisode
	pins := 0
	for _, e := range f.missing {
		off := f.of("")
		switch {
		case e.pinned:
			pins++
		case slices.ContainsFunc(f.leads, func(l seasonLead) bool {
			return slices.Contains(l.Keeps, e.KeepID) || slices.ContainsFunc(e.offers, func(o seasonOffered) bool { return o.pick.Content == l.Content })
		}):
		case off.At >= ms(f.edited) && off.Off[e.KeepID] > ms(f.now):
			until(fromMS(off.Off[e.KeepID]), SeasonWaitsDue)
		default:
			open = append(open, e)
		}
	}
	rest := func(why string) seasonMove {
		if len(f.leads) > 0 {
			why = SeasonWaitsAdd
		}
		if wait.at.IsZero() || len(f.leads) > 0 {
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
		wait = rest(SeasonWaitsAddsOff)
		if len(f.leads) == 0 {
			wait.waits = SeasonWaitsAddsOff
		}
		return wait
	case f.person.After(f.now):
		until(f.person, SeasonWaitsPerson)
		return rest(SeasonWaitsPerson)
	case f.sent() >= seasonSends:
		return rest(SeasonWaitsSends)
	}
	for _, t := range f.tried {
		if at := f.until(t); t.Accounts && at.After(f.now) {
			until(at, SeasonWaitsAccount)
			return rest(SeasonWaitsAccount)
		}
	}

	var without []missingEpisode
	for i := range open {
		e := &open[i]
		e.offers = slices.DeleteFunc(slices.Clone(e.offers), func(o seasonOffered) bool {
			t := f.of(o.pick.Content)
			if at := f.until(t); at.After(f.now) && !f.nothingFor(t, e.KeepID) {
				until(at, SeasonWaitsAccount)
				return true
			}
			// What may be in a torrent that is held is not got from another.
			in := waitsFor[e.KeepID]
			return f.nothingFor(t, e.KeepID) || len(in) > 0 && !slices.Contains(in, o.pick.Content)
		})
		if len(e.offers) == 0 && len(waitsFor[e.KeepID]) == 0 {
			without = append(without, *e)
		}
	}
	if step, ok := chooseLead(open); ok {
		return step
	}
	for _, e := range without {
		switch at, ok := e.wait.Next(); {
		case !ok:
		case !at.After(f.now) && f.free.After(f.now):
			until(f.free, SeasonWaitsDue)
		case !at.After(f.now):
			return seasonMove{do: stepSearch, waits: SeasonWaitsSearch}
		case at.Equal(e.wait.Unasked):
			until(at, SeasonWaitsNoSource)
		default:
			until(at, SeasonWaitsDue)
		}
	}
	return rest(SeasonWaitsRelease)
}

// chooseLead chooses a release for the open episodes, each with those of its
// offers that may be taken now, and the episode whose job gets it. Once a pack is
// there every episode in it that still misses gets its file of it, also one that
// had something better listed. So a pack that is not the best quality there is
// for at least half of them waits (below) until those have theirs. In this order:
//
//   - a pack that is finished on an account, for it costs no send: the one for
//     the most episodes;
//   - a pack that is the best quality there is for at least two. Of several the
//     best quality first, then the most such episodes, then the rank;
//   - the best release of the first episode that has another than such a pack.
func chooseLead(open []missingEpisode) (seasonMove, bool) {
	type group struct {
		step, rank  int   // rank: the sum of its places in the lists it is best in
		all, best   []int // of open
		pack, there bool
	}
	groups := map[string]*group{}
	var order []string
	for i, e := range open {
		best := 0
		for _, o := range e.offers {
			best = max(best, o.step)
		}
		for n, o := range e.offers {
			g := groups[o.pick.Content]
			if g == nil {
				g = &group{}
				groups[o.pick.Content] = g
				order = append(order, o.pick.Content)
			}
			if slices.Contains(g.all, i) {
				continue // the same torrent from another source, which ranks lower
			}
			g.all, g.step = append(g.all, i), max(g.step, o.step)
			g.pack, g.there = g.pack || o.pack, g.there || o.onAccount
			if o.step == best {
				g.best, g.rank = append(g.best, i), g.rank+n
			}
		}
	}
	lead := func(content string, own int) (seasonMove, bool) {
		step := seasonMove{do: stepLead, waits: SeasonWaitsLead, content: content, episode: open[own].Vacancy}
		for _, i := range groups[content].all {
			step.keeps = append(step.keeps, open[i].KeepID)
		}
		at := slices.IndexFunc(open[own].offers, func(o seasonOffered) bool { return o.pick.Content == content })
		step.pick = open[own].offers[at].pick
		return step, true
	}
	// above: most of the episodes in it have nothing better.
	above := func(g *group) bool { return 2*len(g.best) >= len(g.all) }
	below := func(content string) bool { return groups[content].pack && !above(groups[content]) }
	// Equal ones stay in the order of the lists.
	first := func(may func(*group) bool, compare func(a, b *group) int) (string, bool) {
		var out []string
		for _, content := range order {
			if may(groups[content]) {
				out = append(out, content)
			}
		}
		slices.SortStableFunc(out, func(a, b string) int { return compare(groups[a], groups[b]) })
		if len(out) == 0 {
			return "", false
		}
		return out[0], true
	}
	if content, ok := first(func(g *group) bool { return g.pack && g.there && above(g) }, func(a, b *group) int {
		return cmp.Or(cmp.Compare(len(b.all), len(a.all)), cmp.Compare(b.step, a.step))
	}); ok {
		return lead(content, groups[content].all[0])
	}
	if content, ok := first(func(g *group) bool { return g.pack && len(g.best) > 1 && above(g) }, func(a, b *group) int {
		return cmp.Or(cmp.Compare(b.step, a.step), cmp.Compare(len(b.best), len(a.best)), cmp.Compare(a.rank, b.rank))
	}); ok {
		return lead(content, groups[content].best[0])
	}
	for i, e := range open {
		for _, o := range e.offers {
			if slices.Contains(groups[o.pick.Content].best, i) && !below(o.pick.Content) {
				return lead(o.pick.Content, i)
			}
		}
	}
	// Nobody has an offer: what is best of all is below nothing.
	return seasonMove{}, false
}

// unclearWaits is how long a held torrent is not read again after a reading that
// could not tell what is in it, the first, the second and the third time in a
// row. After the next it is keepsFor, and the episodes do not wait for it.
var unclearWaits = []time.Duration{10 * time.Minute, time.Hour, 6 * time.Hour}

// about is the entry of a release, a new one if there is none.
func (st *seasonState) about(content string, now time.Time) *seasonTried {
	i := slices.IndexFunc(st.tried, func(t seasonTried) bool { return t.Content == content })
	if i < 0 {
		i = len(st.tried)
		st.tried = append(st.tried, seasonTried{Content: content})
	}
	t := &st.tried[i]
	if t.At < ms(st.edited) || now.Sub(fromMS(t.At)) >= keepsFor {
		t.Keeps, t.Ends, t.Unclear, t.Again, t.Off = nil, 0, 0, 0, nil // it does not count any more (seasonFacts.counts)
	}
	t.At = ms(now)
	return t
}

// arrived: an account has the torrent, so what none took before says nothing.
func (t *seasonTried) arrived() {
	if t.End == EndAccount {
		t.End = EndNothing
	}
	t.Until, t.Accounts = 0, false
}

func (t *seasonTried) nothing(keep int64) {
	if !slices.Contains(t.Keeps, keep) {
		t.Keeps = append(t.Keeps, keep)
	}
}

// settle turns the leads that are over into what was tried. jobs are those of
// the leads that are still there; adding says of which an add is open.
func (st *seasonState) settle(jobs map[int64]Job, adding map[int64]bool, now time.Time) {
	st.leads = slices.DeleteFunc(st.leads, func(l seasonLead) bool {
		j, there := jobs[l.Job]
		if adding[l.Job] || there && j.Kind == JobSeason && j.active() {
			return false
		}
		if there && j.Kind != JobSeason {
			return true // a person's now
		}
		if there && j.Status == JobDone {
			if slices.ContainsFunc(st.tried, func(t seasonTried) bool { return t.Content == l.Content }) {
				st.about(l.Content, now).arrived()
			}
			return true
		}
		// Of a job that went with its keep nobody can tell whether it sent.
		sent := !there || j.Sent()
		what, until := j.SeasonEnd()
		if what == EndNothing && there {
			off := st.about("", now)
			maps.DeleteFunc(off.Off, func(_, until int64) bool { return until <= ms(now) })
			if off.Off == nil {
				off.Off = map[int64]int64{}
			}
			off.Off[j.KeepID] = ms(now.Add(HeldFor))
		}
		if what == EndNothing && !sent {
			return true
		}
		t := st.about(l.Content, now)
		if sent {
			t.Sent = append(t.Sent, l.Made)
		}
		t.End, t.Until, t.Accounts = what, 0, false
		switch what {
		case EndAccount:
			t.Until, t.Accounts = ms(until), j.noAccount()
		case EndEpisode:
			t.nothing(j.KeepID)
			t.Ends++
		case EndNothing:
			t.End, t.Until = EndAccount, ms(now.Add(HeldFor))
		}
		return true
	})
}

// read notes what the reading of a held torrent for the episodes keeps said, or
// that it failed. gone are those that may not be bound any more, of which it says
// nothing.
func (st *seasonState) read(content string, keeps []int64, got map[int64]Filled, failed bool, gone []int64, now time.Time) {
	t := st.about(content, now)
	t.arrived() // it is held
	unclear := failed
	for _, id := range keeps {
		switch f := got[id]; {
		case failed || f == FilledBound:
		case f == FilledUseless:
			t.End = EndRelease
		case f == FilledUnclear:
			unclear = true
		case !slices.Contains(gone, id): // absent, or its rules do not take it
			t.nothing(id)
		}
	}
	if !unclear {
		t.Unclear, t.Again = 0, 0
		return
	}
	wait := keepsFor
	if t.Unclear < len(unclearWaits) {
		wait = unclearWaits[t.Unclear]
	}
	t.Unclear, t.Again = t.Unclear+1, ms(now.Add(wait))
}

// noAccount reports that a season's job ended because no account took an add of
// anything, not only of its release.
func (j Job) noAccount() bool {
	a, ok := j.LastAttempt()
	return !ok || a.Outcome == "account-full" || a.Outcome == "no-account"
}
