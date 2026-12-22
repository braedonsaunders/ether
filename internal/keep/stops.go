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
	// StopWaits: only the item, or what the reason names, changing. When it
	// comes with a time of its own the title tries again then.
	StopWaits StopRule = iota + 1
	// StopDisprovable: a reading that is able to resume the selection
	// (Settlement.CanResume), taken with the settings and the claim checked
	// again. Any other stop stands for as long as the item is the same,
	// whatever the settings do meanwhile. No reading can do that without
	// the claim that proves the add made the item: see Unproven.
	StopDisprovable
	// StopOnAccount: the account refused, not the release. Going on would
	// spend add after add on it, so the title keeps waiting until the
	// account's credentials change (the add closes) or a Retry.
	StopOnAccount
	// StopRepeats: the title tries again while the add has a selection left,
	// at the time the refusal ends, else after StopRepeat. A refusal without
	// such a time ends the add as failed StopLimit after it was sent.
	StopRepeats
	// StopEnds: the add ends as failed and the next release has its turn.
	StopEnds
)

const (
	StopRepeat = 24 * time.Hour
	StopLimit  = 7 * 24 * time.Hour
	// StopUnproven is how long an add waits for the proof that it made its
	// item. The claim is written within moments of the send or, on a busy
	// machine, never.
	StopUnproven = 24 * time.Hour
)

var stopRules = map[string]StopRule{
	StopAddsOff: StopDisprovable, StopDownloadOff: StopDisprovable, StopTrial: StopDisprovable, StopNoAccount: StopDisprovable,
	StopNotResumable: StopDisprovable, StopNotOurs: StopDisprovable, StopIdentity: StopDisprovable,
	StopInstallation: StopWaits, StopProvider: StopWaits, StopTarget: StopWaits, StopPrivate: StopWaits, StopHeld: StopWaits,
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
func (d Dispatch) Stopped(reason string, until, at time.Time) (due time.Time, failed bool) {
	switch stopRules[reason] {
	case StopEnds:
		return time.Time{}, true
	case StopRepeats:
		switch {
		case d.SelectCount >= MaxSelections:
			return time.Time{}, true
		case !until.IsZero():
			return until, false
		case stamped(ms(d.AuthorizedAt)) && !at.Before(d.AuthorizedAt.Add(StopLimit)):
			return time.Time{}, true
		}
		return at.Add(StopRepeat), false
	}
	return until, false
}

// Unproven reports that the wait of d for the proof that it made its item
// (LinkCreated) is over at at: its files can never be selected, and the add
// has failed. The item stays on the account.
func (d Dispatch) Unproven(at time.Time) bool {
	return stamped(ms(d.AuthorizedAt)) && !at.Before(d.AuthorizedAt.Add(StopUnproven))
}
