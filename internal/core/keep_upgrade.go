package core

// ProfileUpgrade says when a kept title's copy may be replaced by a better
// one, as Radarr and Sonarr do for a file. A stream has nothing to replace, so
// playing never reads it and it is no part of a profile's identity. What is
// absent has a default; what is there counts as it is, false and zero too.
type ProfileUpgrade struct {
	// Allowed is whether kept copies are upgraded; absent is yes.
	Allowed *bool `json:"allowed,omitempty"`
	// UntilQuality is the quality at which a higher one is wanted no more: one
	// of the profile's quality order, which stands for its whole item. Absent
	// is the best quality the profile takes. Anything else is a target nobody
	// can judge by: nothing is upgraded until it is corrected.
	UntilQuality string `json:"untilQuality,omitempty"`
	// UntilScore is the score at which a higher one is wanted no more, counted
	// as MinCustomFormatScore is. Absent, a higher score is wanted only while
	// a higher quality is.
	UntilScore *int `json:"untilScore,omitempty"`
	// MinScoreGain is by how much a score has to be higher; less than one,
	// or absent, is one.
	MinScoreGain *int `json:"minScoreGain,omitempty"`
}

// On reports whether kept copies are upgraded.
func (u *ProfileUpgrade) On() bool { return u == nil || u.Allowed == nil || *u.Allowed }

// Gain is by how much a better score has to be higher, at least one.
func (u *ProfileUpgrade) Gain() int {
	if u == nil || u.MinScoreGain == nil {
		return 1
	}
	return max(1, *u.MinScoreGain)
}

// Clone returns a copy that shares nothing with u.
func (u *ProfileUpgrade) Clone() *ProfileUpgrade {
	if u == nil {
		return nil
	}
	out := *u
	if u.Allowed != nil {
		out.Allowed = new(*u.Allowed)
	}
	if u.UntilScore != nil {
		out.UntilScore = new(*u.UntilScore)
	}
	if u.MinScoreGain != nil {
		out.MinScoreGain = new(*u.MinScoreGain)
	}
	return &out
}

// KeepCopy is what a comparison for a kept title knows of a release: the name
// it was chosen by, and the title's own file with its size, where known.
type KeepCopy struct {
	Name string
	File string // its path; says how many episodes it has, where Name says those of a pack
	Size int64
}

// KeepWhy says in one code why a comparison came out as it did.
type KeepWhy string

const (
	// Why a release is better than the kept copy.
	KeepWhyQuality  KeepWhy = "quality"
	KeepWhyScore    KeepWhy = "score"
	KeepWhyRevision KeepWhy = "revision" // the same group repaired it

	// Why it is not.
	KeepWhyOff              KeepWhy = "off"
	KeepWhyUnknownTarget    KeepWhy = "unknown-target"
	KeepWhyUnknownCopy      KeepWhy = "unknown-copy"
	KeepWhyUnknownCandidate KeepWhy = "unknown-candidate"
	KeepWhyReleaseRule      KeepWhy = "release-rule" // more of a fallback by the owner's rules
	KeepWhyOtherCut         KeepWhy = "other-cut"    // of the film, as Extended is
	KeepWhyLowerQuality     KeepWhy = "lower-quality"
	KeepWhyUnlisted         KeepWhy = "unlisted" // of no quality the profile lists
	KeepWhyLowerScore       KeepWhy = "lower-score"
	KeepWhySmallGain        KeepWhy = "small-gain"
	KeepWhyAtTarget         KeepWhy = "at-target"
	KeepWhySame             KeepWhy = "same"
	KeepWhySize             KeepWhy = "size" // better by its name, not with its size

	// KeepWhyUnknownProfile: the title's profile is gone.
	KeepWhyUnknownProfile KeepWhy = "unknown-profile"
)

// KeepTargetState is where a kept copy is with its profile's target.
type KeepTargetState string

const (
	KeepTargetReached KeepTargetState = "reached" // Why: unlisted, or none
	KeepTargetBelow   KeepTargetState = "below"   // Why: quality or score
	KeepTargetNone    KeepTargetState = "none"    // the profile has no best quality
	KeepTargetOff     KeepTargetState = "off"     // the profile upgrades nothing
	KeepTargetUnknown KeepTargetState = "unknown" // Why: what is not known
)

// KeepTarget is a kept copy's state and, where there is one, the reason.
type KeepTarget struct {
	State KeepTargetState
	Why   KeepWhy
}

// KeepComparison is whether a release is better than the kept copy, why, and
// where the kept copy is with the target.
type KeepComparison struct {
	Better bool
	Why    KeepWhy
	Held   KeepTarget
}
