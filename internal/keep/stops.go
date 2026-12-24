package keep

import "time"

// Why a title's file selection stopped (Job.SelectionStop). Every reason
// has a row in stopRules, which says what ends the wait. The words of an
// account's or a setting's answer are debrid.KeepSelectionStop's.
const (
	// This server's settings, its installation or its claim.
	StopAddsOff      = "adds disabled"
	StopDownloadOff  = "download permission unavailable"
	StopTrial        = "cached only without removal of uncached torrents"
	StopNoAccount    = "account unavailable"
	StopNotResumable = "selection unavailable on this installation"
	StopNotOurs      = "creation not confirmed"
	StopIdentity     = "creation or item identity not confirmed"
	StopInstallation = "another installation"
	StopProvider     = "unsupported provider"
	StopTarget       = "invalid stored file target"
	// The account or its owner.
	StopPermission = "permission denied"
	StopPrivate    = "a private item on the account waits for a file selection"
	// StopHeld is the selection stop of a title whose every release left is
	// on the account under an item that is not its add's.
	StopHeld = "an item on the account waits for a file selection"
	// The release.
	StopNoFile          = "no selectable file"
	StopBlocked         = "file blocked by the provider" // until a known time
	StopInvalid         = "invalid selection"
	StopSelectionsSpent = "selections spent"
)

// StopRule is what ends a selection stop. An item that leaves its wait (its
// files chosen at the provider, deleted, or of dead content) ends every
// one.
type StopRule uint8

const (
	// StopWaits: only the item, or what the reason names, changing.
	StopWaits StopRule = iota + 1
	// StopDisprovable: a reading that is able to resume the selection
	// (Settlement.CanResume), taken with the settings and the claim checked
	// again. Any other stop stands for as long as the item is the same,
	// whatever the settings do meanwhile.
	StopDisprovable
	// StopOnAccount: the account refused, not the release. Going on would
	// spend add after add on it, so the title keeps waiting until the
	// account's credentials change (the add closes) or a Retry.
	StopOnAccount
	// StopRepeats: the title tries again while the add has a selection left,
	// at the time the refusal ends, else every StopRepeat.
	StopRepeats
	// StopEnds: the add ends as failed and the next release has its turn.
	StopEnds
	// StopTimed: the title has no open add. It looks again at the time the
	// stop came with.
	StopTimed
)

const (
	StopRepeat = 6 * time.Hour
	// StopLimit is how long an add waits for the selection of its item's
	// files from its send on, whatever it waits for (Dispatch.unselected
	// names the two exceptions).
	StopLimit = 24 * time.Hour
)

var stopRules = map[string]StopRule{
	StopAddsOff: StopDisprovable, StopDownloadOff: StopDisprovable, StopTrial: StopDisprovable, StopNoAccount: StopDisprovable,
	StopNotResumable: StopDisprovable, StopNotOurs: StopDisprovable, StopIdentity: StopDisprovable,
	StopInstallation: StopDisprovable, StopProvider: StopWaits, StopTarget: StopWaits, StopPrivate: StopWaits, StopHeld: StopTimed,
	StopPermission: StopOnAccount,
	StopNoFile:     StopRepeats, StopBlocked: StopRepeats, StopInvalid: StopRepeats,
	StopSelectionsSpent: StopEnds,
}

// StopRuleOf is the rule of a selection stop; false for a reason without
// one, which waits.
func StopRuleOf(reason string) (StopRule, bool) {
	r, ok := stopRules[reason]
	return r, ok
}

// Stopped is what a selection of d that stopped for reason at at leads to:
// the title waits (due zero), tries again at due, or the add has failed.
// until is when the refusal itself ends, zero when it has no such time.
// cachedOnly: the server starts no download, so no selection is sent again
// and a refusal of the release has nothing to wait for. A stop of the turn d
// was given after the limit ends it, whatever the reason, unless the account
// refused or the stop has a time of its own.
func (d Dispatch) Stopped(reason string, until time.Time, cachedOnly bool, at time.Time) (due time.Time, failed bool) {
	switch rule := stopRules[reason]; {
	case rule == StopEnds, rule != StopOnAccount && until.IsZero() && d.lastTurn():
		return time.Time{}, true
	case rule == StopRepeats:
		if cachedOnly || d.SelectCount >= MaxSelections || until.IsZero() && d.waited(at) {
			return time.Time{}, true
		}
		if until.IsZero() {
			until = at.Add(StopRepeat)
			if end := d.AuthorizedAt.Add(StopLimit); stamped(ms(d.AuthorizedAt)) && end.Before(until) {
				until = end
			}
		}
	}
	return until, false
}

// StopEndsBy is when j's add, sent at sent, ends at the latest although its
// file selection stopped with no time of its own; zero when an account
// refused (StopOnAccount), or the title has no stop or no open add.
func StopEndsBy(j Job, sent time.Time) time.Time {
	if j.SelectionStop == "" || stopRules[j.SelectionStop] == StopOnAccount && j.Kind != JobUpgrade || !stamped(ms(sent)) {
		return time.Time{}
	}
	return sent.Add(StopLimit)
}

// waited reports that d was sent StopLimit before at.
func (d Dispatch) waited(at time.Time) bool {
	return stamped(ms(d.AuthorizedAt)) && !at.Before(d.AuthorizedAt.Add(StopLimit))
}

// lastTurn reports that the selection was handed back to d's job after the
// limit (UpdatedAt says when) and the job has not acted on it.
func (d Dispatch) lastTurn() bool {
	return d.State == DispatchResumeReady && d.waited(d.UpdatedAt)
}

// unlisted is how d ends at a reading that shows its item finished with an
// incomplete file list, or that does not show it and cannot say that it is not
// there, "" when it is read again: StopLimit after the send, once that was so
// StopRepeat before. In the second case the item may be there, and another add
// of its content makes one duplicate; the release is spent, so it makes no more.
func (d Dispatch) unlisted(at time.Time) string {
	if d.State == DispatchUnlisted && d.waited(at) && !at.Before(d.UpdatedAt.Add(StopRepeat)) {
		return attemptFailed
	}
	return ""
}

// unselected is how d ends at a reading that shows its item still waiting
// for the file selection, "" when it goes on waiting for it.
//
//   - An account that refuses is not the release's failure: the add waits
//     for its credentials or a Retry.
//   - When the server starts no download, the first selection was a trial
//     that no later one can repeat (its item could not be removed again). The
//     same release may be sent again, as a new trial, until
//     UnconfirmedMisses; one the provider or its own files refused may not.
//   - An add with no selection left has failed.
//   - A file the provider blocks waits until the block ends.
//   - Of an upgrade, whose title has a copy and tells nobody of a wait, neither
//     lasts longer than StopLimit after the send.
//   - Any other wait ends StopLimit after the send: at once when no reading
//     disproves its reason or the selection cannot be sent (can), else
//     StopRepeat after the selection was handed back for its last turn.
func (d Dispatch) unselected(j Job, in Settlement, can bool, at time.Time) string {
	rule := stopRules[j.SelectionStop]
	switch {
	case j.Kind == JobUpgrade && j.held(at) && d.waited(at):
		return attemptFailed
	case rule == StopOnAccount:
		return ""
	case in.CachedOnly && rule != StopRepeats:
		return unselectedMiss
	case in.CachedOnly, d.SelectCount >= MaxSelections:
		return attemptFailed
	case j.held(at):
		return ""
	case d.waited(at) && (rule == StopWaits || !can || d.lastTurn() && !at.Before(d.UpdatedAt.Add(StopRepeat))):
		return attemptFailed
	}
	return ""
}

// held reports that j's stop holds its add's selection back at at, whatever
// a reading says: the account refuses, or the provider's block has not ended.
func (j Job) held(at time.Time) bool {
	return stopRules[j.SelectionStop] == StopOnAccount || j.SelectionStop == StopBlocked && ms(j.WaitUntil) > ms(at)
}
