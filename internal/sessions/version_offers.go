package sessions

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/lru"
)

type versionOfferScope struct {
	protocol frontend.Protocol
	viewer   int64
	device   string
	handle   string
}

func (v *versionHandles) RememberVersionOffer(scope frontend.VersionScope, handle string, variant core.ReleaseVariant) {
	if scope.Viewer == nil || scope.Device.ID == "" || scope.Protocol != v.protocol || handle == "" {
		return
	}
	if core.IsExplicitVersionSlotSelector(variant.ID) && (variant.Release.ID == "" || variant.Release.ID == variant.ID) {
		// Cold menu slots carry no concrete release.
		variant.Release = core.Release{}
	} else if core.IsAutoVersionSelector(variant.Release.ID) || core.IsExplicitVersionSlotSelector(variant.Release.ID) {
		return
	}
	key := versionOfferScope{scope.Protocol, scope.Viewer.ID, scope.Device.ID, normalizeVersionHandle(handle)}
	// Only stream facts participate in track selection. Do not retain heavy
	// probe data such as keyframe tables for every rendered menu.
	info := variant.Info
	variant.Info = core.MediaInfo{Streams: slices.Clone(info.Streams), Estimated: info.Estimated, ExternalProbe: info.ExternalProbe}
	if variant.SourceEstimate != nil {
		estimate := variant.PlaybackFacts()
		variant.SourceEstimate = &core.MediaInfo{Streams: slices.Clone(estimate.Streams), Estimated: estimate.Estimated}
	}
	b := v.broker
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.versionOffersShown == nil {
		b.versionOffersShown = lru.New(lru.Options[versionOfferScope, core.ReleaseVariant]{MaxEntries: 4096})
	}
	if previous, ok := b.versionOffersShown.Get(key); ok && variant.ID == variant.Release.ID &&
		previous.Release.ID == variant.Release.ID && core.IsExplicitVersionSlotSelector(previous.ID) {
		variant.ID = previous.ID
	}
	b.versionOffersShown.Add(key, variant)
}

func (b *Broker) shownVersionOffer(protocol frontend.Protocol, viewer int64, device, handle string) core.ReleaseVariant {
	b.mu.Lock()
	defer b.mu.Unlock()
	if handle == "" || b.versionOffersShown == nil {
		return core.ReleaseVariant{}
	}
	offer, _ := b.versionOffersShown.Get(versionOfferScope{protocol, viewer, device, handle})
	return offer
}

func selectedOfferedAudio(intent *frontend.PlayIntent, offered core.MediaInfo) (*core.StreamInfo, int) {
	if !intent.AudioSet && intent.AudioOrdinal == nil {
		return nil, -1
	}
	index := intent.Options.AudioStream
	if !intent.AudioSet {
		index, _ = sourceTrackIndex(offered, "audio", *intent.AudioOrdinal)
	}
	for pos := range offered.Streams {
		stream := &offered.Streams[pos]
		if stream.Type == "audio" && stream.Index == index && stream.Language != "" {
			return stream, pos
		}
	}
	return nil, -1
}

func remapOfferedAudio(intent *frontend.PlayIntent, offered, opened core.MediaInfo) {
	if !intent.AudioSet && intent.AudioOrdinal == nil {
		return
	}
	stream, pos := selectedOfferedAudio(intent, offered)
	intent.AudioOrdinal = nil
	intent.AudioSet, intent.Options.AudioStream = false, -1
	if stream != nil {
		if match := frontend.ResolveAudio(stream, pos, opened); match >= 0 {
			intent.AudioSet, intent.Options.AudioStream = true, opened.Streams[match].Index
		}
	}
}

// listedVersionOffer fills a concrete handle from the title-scoped index
// when the original menu is no longer in memory.
func (b *Broker) listedVersionOffer(item core.RatingKey, release string, offer core.ReleaseVariant) core.ReleaseVariant {
	if offer.Release.ID == "" && b.deps.LookupVersionRelease != nil {
		if current, ok := b.deps.LookupVersionRelease(item, release); ok {
			offer.Release = current
		}
	}
	return offer
}

// exactVersionContext reuses the advertised release if it carries enough
// metadata to resolve. A display-only active row can use the local index.
func (b *Broker) exactVersionContext(ctx context.Context, item core.RatingKey, release string, offer core.ReleaseVariant) context.Context {
	candidate := offer.Release
	if b.deps.LookupVersionRelease != nil {
		if current, ok := b.deps.LookupVersionRelease(item, release); ok {
			candidate = current
		}
	}
	if candidate.ID == release && (candidate.Protocol != "" || candidate.NZBURL != "" || candidate.NZBRef != "" || candidate.GUID != "") {
		return core.WithExactReleaseChoice(ctx, candidate)
	}
	return ctx
}

// pickedSlotFor is the explicit version slot whose listed release a handle
// play opens as release, or "" when the menu did not list release under one.
func pickedSlotFor(release string, chosen *core.ReleaseVariant, offered core.ReleaseVariant) string {
	for _, v := range []*core.ReleaseVariant{chosen, &offered} {
		if v != nil && v.Release.ID == release && core.IsExplicitVersionSlotSelector(v.ID) && v.ID != core.VersionCopySelector {
			return v.ID
		}
	}
	return ""
}

// withPickPatience ends the returned context when the copies of the picked version have
// had their time: all of it while nothing else is known to be ready, else only until none
// of them delivers.
func (b *Broker) withPickPatience(ctx context.Context, v *core.User, title *core.Title, req frontend.PlanRequest, picked core.Release) (context.Context, context.CancelFunc) {
	pressed := frontend.NewPickedPress(time.Now())
	source, ok := b.deps.Playback.(sourceArrival)
	var silent time.Duration
	silence, knows := b.deps.Playback.(frontend.SilentCopies)
	switch {
	case !ok:
	case knows && silence.CopySilent(v, req.Item, req.Caps):
		silent = frontend.SilentTitleWait
	case b.otherVersionReady(ctx, v, title, req, picked):
		silent = frontend.PickedSilentWait
	}
	return pressed.Limit(ctx, silent, frontend.PickedVersionWait, func() (arriving, disk bool) {
		if !ok {
			return false, false
		}
		return source.SourceArriving(v, req.Item, req.Caps)
	})
}

// titleSilent reports that a copy of the title sends nothing.
func (b *Broker) titleSilent(v *core.User, req frontend.PlanRequest) bool {
	silence, ok := b.deps.Playback.(frontend.SilentCopies)
	return ok && silence.CopySilent(v, req.Item, req.Caps)
}

// noteSilentPick notes a picked copy that was given up because it sent nothing. Auto does
// not wait as long for each of the others then.
func (b *Broker) noteSilentPick(v *core.User, req frontend.PlanRequest, picked core.Release, err error) {
	silence, ok := b.deps.Playback.(frontend.SilentCopies)
	source, looks := b.deps.Playback.(sourceArrival)
	if !ok || !looks || !errors.Is(err, context.Canceled) {
		return
	}
	if arriving, disk := source.SourceArriving(v, req.Item, req.Caps); !arriving && !disk {
		silence.NoteReleaseSilent(v, req.Item, req.Caps, picked)
	}
}

type sourceArrival interface {
	SourceArriving(*core.User, core.RatingKey, core.ClientCaps) (arriving, disk bool)
}

// otherVersionReady reports a listed version that can take over for the picked one at once.
// It asks nobody but the local list.
func (b *Broker) otherVersionReady(ctx context.Context, v *core.User, title *core.Title, req frontend.PlanRequest, picked core.Release) bool {
	if b.deps.ProjectVersionSlots == nil {
		return false
	}
	local := core.WithLocalResponse(core.WithColdDetail(ctx, title.Key))
	slots, _ := b.deps.ProjectVersionSlots(local, core.ResolveRequest{Title: title, Client: req.Caps, User: v}, core.MaxVariants, true)
	var broken func(core.Release) bool
	if b.deps.VersionSourceUnavailable != nil {
		broken = func(r core.Release) bool { return b.deps.VersionSourceUnavailable(title.Key, r) }
	}
	return slices.ContainsFunc(slots, func(slot core.ReleaseVariant) bool {
		return frontend.ReadyInstead(slot, req.Version, picked, broken)
	})
}

// forgetPickedSubtitle drops a subtitle track that was chosen by its number in another file.
func forgetPickedSubtitle(intent *frontend.PlayIntent) {
	if intent.SubtitleSet && intent.Options.SubtitleStream >= 0 {
		intent.SubtitleSet, intent.Options.SubtitleStream = false, -1
	}
	if intent.SubtitleOrdinal != nil && *intent.SubtitleOrdinal >= 0 {
		intent.SubtitleOrdinal = nil
	}
}
