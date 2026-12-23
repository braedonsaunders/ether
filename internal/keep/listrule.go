package keep

// ListState is what became of a title of a list.
type ListState string

const (
	ListWaiting ListState = "waiting" // for its turn to be kept
	ListAsking  ListState = "asking"  // for a yes: the list grew suddenly
	ListKept    ListState = "kept"
	ListLeaving ListState = "leaving" // the list does not have it any more, which is still to be seen to
	ListLeft    ListState = "left"    // and it stays with what is held of it, wanting nothing
	ListStopped ListState = "stopped" // by a person: the list does not bring it back
)

const (
	// A list grew suddenly when more titles than listGrowth are new since it was
	// last read whole, and more than one for every listGrowthPart it had then.
	listGrowth     = 20
	listGrowthPart = 4
)

// grewSuddenly reports whether so many new titles wait for a yes, on a list that
// had so many when it was last read whole. Before the first time there is no
// growth: all of that is one import.
func grewSuddenly(readWhole bool, had, anew int) bool {
	return readWhole && anew > listGrowth && anew*listGrowthPart > had
}

// listFacts is what decides what becomes of a title of a list.
type listFacts struct {
	state ListState // "" for one the list did not have
	// on: a reading has it, among those that count. whole: the reading is a
	// complete one; a list that is switched off has no title, and that is whole.
	on, whole bool
	// asks: it is new since the list was last read whole, and that grew suddenly.
	asks bool
	// What is only asked with the title locked, for one that is leaving.
	locked bool
	others bool // somebody or something else wants it
	held   bool // it has or had a copy
	adding bool // an add of it is open
}

// listMove is what is done with the title's keep.
type listMove uint8

const (
	listNothing listMove = iota
	listResume           // it wants again what it wanted
	listRest             // it keeps what it has and wants nothing
	listRelease          // the list's reason goes, and the keep with the last one
)

// nextListed is the one rule for a title of a list: its next state, "" for no row
// at all, and what is done with its keep. That a waiting title gets its keep is
// the feeder's (Lists).
//
// Only a whole reading lets a title go. What is held never goes, and an open add is
// waited for. What a person stopped stays stopped, on the list or not.
func nextListed(f listFacts) (ListState, listMove) {
	switch {
	case f.state == ListStopped:
		return ListStopped, listNothing
	case f.on:
		switch f.state {
		case ListAsking:
			return ListAsking, listNothing
		case ListKept, ListLeaving:
			return ListKept, listNothing
		case ListLeft:
			return ListKept, listResume
		}
		if f.asks {
			return ListAsking, listNothing
		}
		return ListWaiting, listNothing
	case !f.whole || f.state == ListLeft:
		return f.state, listNothing
	case f.state != ListKept && f.state != ListLeaving:
		return "", listNothing
	case !f.locked:
		return ListLeaving, listNothing
	case f.others:
		return "", listRelease
	case f.held:
		return ListLeft, listRest
	case f.adding:
		return ListLeaving, listNothing
	}
	return "", listRelease
}
