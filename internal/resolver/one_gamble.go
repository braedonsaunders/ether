package resolver

import (
	"context"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
)

// audioHeard is what is known of a copy's wanted audio.
type audioHeard uint8

const (
	// heardNoMatter: no language is wanted, or the name states other ones.
	heardNoMatter audioHeard = iota
	heardUnknown             // nobody has opened it and its name does not say
	heardNamed               // its name states the language
	heardOpened              // only opening it showed that it has it
	heardLacking             // opening it showed that it has not
)

func (h audioHeard) right() bool { return h == heardNamed || h == heardOpened }

// arrangeOneGamble applies oneGamble to a list Auto picks from. It comes after
// the last sort of that list: a sort knows one preference, this rule how far a
// Play may go for a better copy.
func (s *Service) arrangeOneGamble(ctx context.Context, req core.ResolveRequest, cands []candidate, trace *Trace) []candidate {
	if len(cands) < 2 || !core.IsAutoVersionSelector(req.Prefer) || req.PreferredOnly {
		return cands
	}
	setAside := func(c candidate) bool { return s.setAside(req.Title.Key, c.rel) != "" }
	return oneGamble(cands, !freshPlay(req, core.PlaybackAudioSearch(ctx)), req.ResumePlayback, declaredHeight(req.Client), setAside, trace)
}

// oneGamble is the one place that weighs a copy already found right against
// the others. Such a copy must not lead for good only because it was once
// opened, and no Play may work through unopened copies while it is there. So a
// Play opens at most one of them: where the found copy was known right only by
// opening, or is below the profile's quality, the best copy of better quality
// that nobody has opened goes first; where its name states the language it
// keeps its place otherwise. The found copy comes next in either case, ahead
// of every other copy nobody has opened and of every one found lacking. A
// retry of the same Play (again) takes no second gamble. A title half watched
// (resumed) takes none and keeps the order the sorts gave it: the copy being
// watched is not left for a better one.
//
// height is what the device asked for, or 0; setAside reports a copy that an
// earlier request found unfit. Applying it twice changes nothing.
func oneGamble(cands []candidate, again, resumed bool, height int, setAside func(candidate) bool, trace *Trace) []candidate {
	found := slices.IndexFunc(cands, func(c candidate) bool { return c.heard.right() && !c.loose })
	if found < 0 {
		return cands
	}
	// The mark keeps it next in line: the walk does not set it aside as a
	// much lower quality, and recovery takes it first.
	cands[found].nextInLine = true
	if resumed {
		return cands
	}
	proven := cands[found]
	gamble := -1
	if !again && !proven.localFirst {
		for i, c := range cands {
			if c.heard == heardUnknown && betterQuality(c, proven) &&
				(proven.heard == heardOpened || proven.fallback && !c.fallback) &&
				servesAsWell(c, proven) && !(height > 0 && c.rel.Info.Height > height && proven.rel.Info.Height <= height) &&
				!setAside(c) {
				gamble = i
				break
			}
		}
	}
	// The found copy moves ahead of the first copy it must precede.
	at := found
	for i, c := range cands[:found] {
		if (c.heard == heardUnknown || c.heard == heardLacking) && !c.localFirst && mayPrecede(proven, c) {
			at = i
			break
		}
	}
	if gamble >= 0 {
		at = min(at, gamble)
	} else if at == found {
		return cands
	}
	ordered := append(make([]candidate, 0, len(cands)), cands[:at]...)
	if gamble >= 0 {
		ordered = append(ordered, cands[gamble])
	}
	ordered = append(ordered, proven)
	for i := at; i < len(cands); i++ {
		if i == found || i == gamble {
			continue
		}
		c := cands[i]
		if trace != nil && i < found && c.heard == heardUnknown && betterQuality(c, proven) &&
			c.trace >= 0 && c.trace < len(trace.Candidates) && trace.Candidates[c.trace].Reason == "" {
			trace.Candidates[c.trace].Reason = "not tried: a Play opens one unchecked copy at most"
		}
		ordered = append(ordered, c)
	}
	return ordered
}

// betterQuality reports whether the profile puts a's picture above b's.
// Release scores, sizes and names between copies of one quality do not: a copy
// already found right is reused at once against those.
func betterQuality(a, b candidate) bool {
	if a.fallback != b.fallback {
		return b.fallback
	}
	if a.keys.position != b.keys.position {
		return a.keys.position > b.keys.position
	}
	return a.keys.position == 0 && a.rel.Info.ResolutionTier() > b.rel.Info.ResolutionTier()
}

// mayPrecede reports that nothing about the device, the connection or the
// title's identity puts a behind b.
func mayPrecede(a, b candidate) bool {
	return a.videoPenalty <= b.videoPenalty && a.bandwidth >= b.bandwidth &&
		(!a.identityWeak || b.identityWeak) && (!a.identityConflict || b.identityConflict)
}

// servesAsWell reports that a, opened in b's stead, plays no worse on this
// device and is no doubtful choice. An add-on's own order is not second-guessed.
func servesAsWell(a, b candidate) bool {
	return mayPrecede(a, b) && !a.loose && a.langOK &&
		(a.autoVideo != autoVideoEncode || b.autoVideo == autoVideoEncode) &&
		(!a.starved || b.starved) && (!a.belowScore || b.belowScore) &&
		a.keys.sourceBand == b.keys.sourceBand && a.keys.addonOrder == 0 && b.keys.addonOrder == 0
}

// freshPlay reports a request that is not a retry of one Play: nothing it
// already tried is excluded and no search for other audio is under way.
func freshPlay(req core.ResolveRequest, search *core.AudioSearch) bool {
	return len(req.Exclude) == 0 && len(req.ExcludeReleases) == 0 && search.Remaining() < 0
}
