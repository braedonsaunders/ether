package keep

// ListState is what became of a title of a list.
type ListState string

const (
	ListNew     ListState = "new"     // seen in a part of the list; the next whole reading decides
	ListBeyond  ListState = "beyond"  // on the list, but not among the first ones that count
	ListWaiting ListState = "waiting" // for its turn to be kept
	ListAsking  ListState = "asking"  // for a yes: the list grew suddenly
	ListKept    ListState = "kept"    // the only state in which the list wants it
	ListLeaving ListState = "leaving" // the list wants it no more, and its keep is still to be put to rest
	ListLeft    ListState = "left"    // it stays with what is held of it, wanting nothing
	ListStopped ListState = "stopped" // by a person: the list does not bring it back
)

const (
	// A list grew suddenly when more titles than listGrowth are new since it was
	// last read whole, and more than one for every listGrowthPart it had then.
	listGrowth     = 20
	listGrowthPart = 4
)

// grewSuddenly reports whether so many new titles wait for a yes, on a list that
// had so many when it was last read whole.
func grewSuddenly(had, anew int) bool {
	return anew > listGrowth && anew*listGrowthPart > had
}

// listFacts is what decides what becomes of a title of a list.
type listFacts struct {
	state ListState // "" for one the list did not have
	// on: the reading has it. counts: among the titles that count, which is all of
	// them, or the first ones if a person chose that. A list that is switched off
	// has no title, and that is a whole reading.
	on, counts, whole bool
	// admits: the reading may bring titles in. A whole one may; a part only before
	// the first whole one, and only if the place of a title does not matter.
	admits bool
	// imports: the list was not read whole since it was switched on or more of its
	// titles were asked for. That was a yes to all that is on it.
	imports bool
	asks    bool // it is new on the list, which grew suddenly
	keeps   bool // it has a keep for which the list is a reason
	// Of one that is leaving, asked with its title locked.
	locked bool
	others bool // somebody or something else wants it
	stays  bool // something of it is held, or a person chose an episode of it
}

// listMove is what is done with the keep of a title that is leaving.
type listMove uint8

const (
	listNothing listMove = iota
	listRest             // it keeps what it has and wants nothing
	listRelease          // the list's reason goes, and the keep with the last one
)

// nextListed is the one rule for a title of a list: its next state, "" for no row
// at all, and what is done with its keep. That a waiting title gets its keep is
// the feeder's (Lists).
//
// Only a whole reading lets a title go. What is held never goes. What a person
// stopped stays stopped, on the list or not.
func nextListed(f listFacts) (ListState, listMove) {
	switch {
	case f.state == ListStopped:
		return ListStopped, listNothing
	case f.locked:
		if !f.others && f.stays {
			return ListLeft, listRest
		}
		if f.on {
			return ListBeyond, listRelease
		}
		return "", listRelease
	case f.on && !f.admits:
		if f.state == "" {
			return ListNew, listNothing
		}
		return f.state, listNothing
	case f.on && f.counts:
		switch {
		case f.state == ListKept:
			return ListKept, listNothing
		case f.state == ListAsking && !f.imports, f.asks && !f.imports && (f.state == "" || f.state == ListNew):
			return ListAsking, listNothing
		}
		return ListWaiting, listNothing
	case !f.whole:
		return f.state, listNothing
	}
	switch {
	case f.state == ListLeft, f.state == ListLeaving:
		return f.state, listNothing
	case f.state == ListKept, f.keeps:
		return ListLeaving, listNothing
	case f.on:
		return ListBeyond, listNothing
	}
	return "", listNothing
}
