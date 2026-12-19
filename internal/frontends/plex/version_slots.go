package plex

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	clientcaps "github.com/braedonsaunders/ether/internal/frontend/kit/caps"
	"github.com/braedonsaunders/ether/internal/frontend/kit/libpath"
	"github.com/braedonsaunders/ether/internal/frontend/kit/quality"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

func versionIdentity(v frontend.ReleaseVariant) string {
	if v.ID != "" {
		return v.ID
	}
	return v.Release.ID
}

type slotMediaRender func(context.Context, map[frontend.VariantRef]int64) []model.Media

// slotMediaPage collects the exact pairs used by a rendered page, then
// finishes each row with the durable IDs assigned in that batch.
type slotMediaPage struct {
	refs   []frontend.VariantRef
	finish []func(context.Context, map[frontend.VariantRef]int64)
}

func (s *Server) finishSlotPage(ctx context.Context, pr *Request, page *slotMediaPage) {
	if page == nil || len(page.refs) == 0 || pr.versionErr != nil {
		return
	}
	ids, err := s.renderVariantIDs(ctx, pr, page.refs)
	if err != nil {
		return
	}
	for _, finish := range page.finish {
		finish(ctx, ids)
	}
}

func slotRef(t *frontend.Title, v frontend.ReleaseVariant) frontend.VariantRef {
	return frontend.VariantRef{Key: t.Key, ReleaseID: versionIdentity(v)}
}

func (s *Server) variantRefs(t *frontend.Title, versions []frontend.ReleaseVariant) []frontend.VariantRef {
	var refs []frontend.VariantRef
	if s.variantIDs != nil {
		for _, v := range versions {
			if !v.Auto {
				refs = append(refs, slotRef(t, v))
			}
		}
	}
	return refs
}

func (s *Server) variantMediaID(t *frontend.Title, v frontend.ReleaseVariant, ids map[frontend.VariantRef]int64) int64 {
	if v.Auto || s.variantIDs == nil {
		return int64(t.Key)
	}
	return ids[slotRef(t, v)]
}

func (s *Server) variantIDsFor(ctx context.Context, refs []frontend.VariantRef) (map[frontend.VariantRef]int64, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	ids, err := s.variantIDs.shared.ReadIDs(ctx, refs)
	if err != nil {
		return nil, err
	}
	if ids == nil {
		ids = make(map[frontend.VariantRef]int64, len(refs))
	}
	for _, ref := range refs {
		if ids[ref] == 0 {
			id := unboundVariantPartID(ref)
			s.variantIDs.rememberUnbound(ref, id)
			ids[ref] = id
		}
	}
	return ids, nil
}

const optionalPlexReadBudget = 250 * time.Millisecond

// Bound optional episode reads separately so a slow database read leaves
// the main metadata response time to finish.
func episodeBrowseReadContext(ctx context.Context, pr *Request) (context.Context, context.CancelFunc) {
	if !pr.episodeBrowse {
		return ctx, func() {}
	}
	budget := optionalPlexReadBudget
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(deadline)/2)
	}
	return context.WithTimeout(ctx, budget)
}

func (s *Server) renderVariantIDs(ctx context.Context, pr *Request, refs []frontend.VariantRef) (map[frontend.VariantRef]int64, error) {
	readCtx, cancel := episodeBrowseReadContext(ctx, pr)
	defer cancel()
	ids, err := s.variantIDsFor(readCtx, refs)
	if err != nil {
		if pr.episodeBrowse && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
			pr.episodeBrowsePartial = true
			if !pr.enrichmentOptional {
				s.log.WarnContext(ctx, "episode versions unavailable for metadata", "err", err)
			}
		} else {
			pr.versionErr = err
		}
	}
	return ids, err
}

// slotMedia is the single projection for configured menus, including hubs.
// Settings choose the fixed identities. A detected language can add an
// offer for a missing language. No release search occurs here.
func (s *Server) slotMedia(ctx context.Context, pr *Request, t *frontend.Title, library string, versions []frontend.ReleaseVariant, ids map[frontend.VariantRef]int64, info frontend.MediaInfo, ps *frontend.PlaySession, resumed resumedVersionResult, stamp int64, streams, batchDetail, searchSummary bool, selectedChapterMedia *frontend.MediaInfo) []model.Media {
	ik := s.playIdentityFor(pr, t.Key)
	now := s.now()
	issuePlayID := !batchDetail || ps != nil || s.playIDs.has(ik)
	streamIK := ik
	if !issuePlayID {
		streamIK = playIdentityKey{}
	}
	var pin pinnedVariants
	if issuePlayID {
		pin = s.playIDs.pinned(ik, ps != nil || s.trackRestarts.pending(ik, now), now)
	}
	selected := pin.selected
	caps := s.clientCapsForKey(pr, t.Key)
	mobileDetail := streams && !batchDetail && pr.catalogueDetailKey == t.Key && clientcaps.AndroidMobile(caps)
	mobileSummary := searchSummary && clientcaps.AndroidMobile(caps)
	mobileQueue := streams && pr.versionFlowKey == t.Key && clientcaps.AndroidMobile(caps)
	var warmRelease string
	if ps == nil && !resumed.ok && pr.User != nil {
		if source, ok := s.playback().(frontend.WarmReleaseProber); ok {
			if warm, id, found := source.WarmProbeRelease(pr.User, caps, t.Key); found {
				info, warmRelease = warm, id
			}
		}
	}
	var (
		resumedInfo     = resumed.info
		resumedRel      = resumed.rel
		resumedSelector = resumed.selector
		hasResumed      = resumed.ok
		slotInfo        = info
		infoTarget      int64
	)
	lastPlayed := func(release string) int64 {
		if pin.lastMedia != 0 && release != "" && pin.lastRelease == release &&
			slices.ContainsFunc(versions, func(v frontend.ReleaseVariant) bool {
				return s.variantMediaID(t, v, ids) == pin.lastMedia
			}) {
			return pin.lastMedia
		}
		return 0
	}
	var savedMedia int64
	if mobileDetail && hasResumed {
		savedMedia = lastPlayed(resumedRel.ID)
	}
	// After an explicit mobile choice stops, the resumed probe belongs
	// to its admitted row even if Auto also points at the same file.
	stoppedExplicit := ps == nil && savedMedia != 0 && savedMedia != int64(t.Key)
	// Keep a stopped Auto session's tracks from overriding a different,
	// concrete Auto pick the resolver has now probed.
	if ps == nil && hasResumed && !pin.frozen && frontend.IsAutoVersionSelector(resumedSelector) &&
		(savedMedia == 0 || savedMedia == int64(t.Key)) &&
		len(versions) > 0 && versions[0].Release.ID != resumedRel.ID &&
		!versions[0].Info.Estimated && versions[0].Info.HasPlayableMedia() {
		hasResumed = false
		info = frontend.MediaInfo{Estimated: true}
		slotInfo = info
	}
	if ps != nil {
		if selected == 0 && mobileDetail && !ps.PreparedOnly && ps.Resolution != nil {
			selected = lastPlayed(ps.Resolution.Release.ID)
		}
		if selected == 0 {
			selected = int64(t.Key)
			if ps.Resolution != nil && !frontend.IsAutoVersionSelector(ps.Resolution.VersionSelector) {
				if mobileDetail {
					if at := playedSlotIndex(versions, ps.Resolution.VersionSelector, ps.Resolution.Release); at >= 0 {
						selected = s.variantMediaID(t, versions[at], ids)
					}
				} else {
					for _, v := range versions {
						if !v.Auto && ((ps.Resolution.Release.ID != "" && v.Release.ID == ps.Resolution.Release.ID) ||
							v.ID == ps.Resolution.VersionSelector) {
							selected = s.variantMediaID(t, v, ids)
							break
						}
					}
				}
			}
		}
		infoTarget = selected
	} else {
		if hasResumed {
			slotInfo = resumedInfo
			explicitSlot := frontend.IsExplicitVersionSlotSelector(resumedSelector)
			if len(versions) > 0 && versions[0].Remembered && (versions[0].Release.ID == resumedRel.ID || !explicitSlot) {
				infoTarget = int64(t.Key)
			} else {
				for _, v := range versions {
					if resumedRel.ID != "" && v.Release.ID == resumedRel.ID {
						infoTarget = s.variantMediaID(t, v, ids)
						break
					}
				}
				if infoTarget == 0 && explicitSlot {
					for _, v := range versions {
						if v.ID == resumedSelector {
							infoTarget = s.variantMediaID(t, v, ids)
							break
						}
					}
				}
				if infoTarget == 0 && !explicitSlot {
					infoTarget = int64(t.Key)
				}
			}
		} else if !info.Estimated && info.HasPlayableMedia() && len(versions) > 0 {
			auto := versions[0]
			placeholder := auto.Release.ID == "" || strings.HasPrefix(auto.Release.ID, frontend.VersionSelectorPrefix)
			if (placeholder || auto.Release.ID == warmRelease) && (auto.Info.Estimated || !auto.Info.HasPlayableMedia()) {
				infoTarget = int64(t.Key)
			}
		}
		if selected == 0 {
			// A probe from a stopped explicit version can still describe
			// that row. The default action should go through Auto.
			selected = int64(t.Key)
		}
		if mobileDetail && hasResumed {
			if savedMedia != 0 {
				selected, infoTarget = savedMedia, savedMedia
			} else if !frontend.IsAutoVersionSelector(resumedSelector) {
				if at := playedSlotIndex(versions, resumedSelector, resumedRel); at >= 0 {
					selected = s.variantMediaID(t, versions[at], ids)
					infoTarget = selected
				}
			}
		}
	}
	out := make([]model.Media, 0, len(versions))
	usedLabels := make(map[string]bool, len(versions))
	compactLabels := make(map[string]bool, len(versions))
	plexWeb := strings.EqualFold(pr.Product, "Plex Web")
	webCopyOnly := s.webVideoEncodeDisabled(pr, caps)
	configuredAuto := len(versions) > 0 && versions[0].ID == frontend.KindAutoVersionID
	compactMenu := len(versions) > 1 && streams && compactPlexVersionMenu(pr) &&
		(webCopyOnly || configuredAuto || slices.ContainsFunc(versions, hasVersionAvailability))
	// A plain Watch uses Android's own Media ranking. Expose only Auto as
	// a delivery candidate before admission. The picker still gets each
	// issued ID, Part key, source resolution and known source bitrate.
	mobileAutoOnly := (mobileDetail || mobileQueue) && (ps == nil && !pin.frozen || ps != nil && ps.PreparedOnly) &&
		selected == int64(t.Key) && len(versions) > 1 && configuredAuto
	usedFiles := make(map[string]bool, len(versions))
	appleTV := strings.EqualFold(pr.Product, "Plex for Apple TV")
	htmlTV := plexSmartTVClient(pr)
	_, hasReleaseChoices := s.svc().variants.(frontend.ReleaseChoiceSource)
	stored := selection{}
	if streams {
		stored = s.selections.get(pr.User.ID, int64(t.Key))
	}
	probedRelease := ""
	if ps != nil && ps.Resolution != nil {
		probedRelease = ps.Resolution.Release.ID
	} else if hasResumed {
		probedRelease = resumedRel.ID
	}
	probed := !slotInfo.Estimated && slotInfo.HasPlayableMedia()
	for _, v := range versions {
		id := s.variantMediaID(t, v, ids)
		// Home can expose an alternate only after its ID has been published.
		// Detail and playback still admit the full configured menu.
		if id == 0 && buildingHomeScreen(ctx) {
			continue
		}
		listedChoice := isReleaseChoice(v.ID) && (ps == nil || id != selected)
		offered := v.Release
		claimed := v.Info
		appliedSlotProbe := false
		// An explicit slot and Auto can refer to the same release. Give
		// Auto its real tracks when that release was probed through the
		// explicit slot. A different Auto pick keeps its own facts.
		sameRelease := probedRelease != "" && v.Release.ID == probedRelease
		if sameRelease && ps != nil && ps.Resolution != nil {
			sameRelease = v.Release.SelectedFileScope() == ps.Resolution.Release.SelectedFileScope()
		} else if sameRelease && hasResumed {
			sameRelease = v.Release.SelectedFileScope() == resumedRel.SelectedFileScope()
		}
		playedSlot := id == infoTarget && (probed || (ps != nil && (!sameRelease || v.Info.Estimated)))
		// A saved Auto probe can fill the unresolved Auto row. A cold
		// explicit slot can show its own saved probe until it has a pick.
		resumedSlot := ps == nil && hasResumed && placeholderSlot(v)
		playedDetail := mobileDetail && !v.Auto && hasResumed && id == selected && id == infoTarget
		playedSlot = playedSlot && (ps != nil || !hasResumed || sameRelease || resumedSlot || playedDetail)
		resumedAuto := resumedSlot && streams && !batchDetail && pr.versionItemKey == t.Key &&
			frontend.IsAutoVersionSelector(resumedSelector)
		probedAuto := v.Auto && probed && !stoppedExplicit && (sameRelease || resumedAuto)
		if playedSlot || probedAuto {
			v.Info = slotInfo
			appliedSlotProbe = probed && slotInfo.Video() != nil
			if ps != nil && ps.Resolution != nil && (ps.Resolution.Release.Name != "" || ps.Resolution.Release.Info.Height > 0) {
				v.Release = ps.Resolution.Release
			} else if ps == nil && hasResumed && (resumedRel.Name != "" || resumedRel.Info.Height > 0) {
				if playedDetail || v.Release.ID == "" || strings.HasPrefix(v.Release.ID, frontend.VersionSelectorPrefix) || v.Release.ID == resumedRel.ID {
					v.Release = resumedRel
				}
			}
		}
		probedVideo := !v.Info.Estimated && v.Info.Video() != nil
		if probedVideo && v.Info.Size > 0 && v.Release.Size <= 0 {
			v.Release.Size = v.Info.Size
		}
		labelVariant := v
		// An explicit torrent slot describes the advertised release, which
		// may be a pack. Keep the offered size if playback refreshed the
		// same release. The Part still uses the selected file's probe.
		if v.Release.Protocol == frontend.ProtocolTorrent && frontend.IsExplicitVersionSlotSelector(v.ID) && v.Release.Size > 0 {
			if offered.ID == v.Release.ID && offered.Size > 0 {
				labelVariant.Release.Size = offered.Size
			}
			labelVariant.Info.Size, labelVariant.Info.FileSize = 0, 0
		}
		bareLabel := v.Label == "" || !strings.Contains(v.Label, " · ")
		if probedVideo && !v.FixedLabel && !isReleaseChoice(v.ID) &&
			(appliedSlotProbe || bareLabel || probeDisagrees(claimed, v.Info)) {
			labelVariant.Label = probedVariantTitle(v.Auto, labelVariant.Release, claimed, labelVariant.Info)
		}
		label := quality.VariantLabel(labelVariant)
		// Plex apps choose a Media on their own for the main Play action, by
		// its file facts, and send it exactly like a Watch Version pick.
		// Listed release choices and versions that cannot start now get the
		// cold-slot shape until admission on other clients, with display
		// resolution and bitrate supplied separately. HTML TV apps
		// need the facts to build MediaVersion. Plex Web also hides
		// unverified alternatives, and Apple TV hides above-ceiling offers.
		coldWebOffer := plexWeb && (v.Info.Estimated || !v.Info.HasPlayableMedia())
		webPickerOnly := webCopyOnly && streams && !v.Auto && id != selected &&
			(coldWebOffer || v.Availability == frontend.VersionUnavailable)
		manualOffer := listedChoice || (!v.Auto && id != selected && (coldWebOffer || (appleTV && v.AboveProfileLimit) ||
			(!htmlTV && manualOnlyOffer(v, v.Info))))
		mobileManual := mobileAutoOnly && !v.Auto
		manualOffer = manualOffer || mobileManual
		// ReleaseChoiceSource appends the extra picker offers after the
		// configured slots. Keep their labels and IDs, and reserve file facts
		// for the chosen offer once it is admitted. Android ranks those facts
		// for Watch even when a different Media is marked selected.
		pickerOnly := hasReleaseChoices && listedChoice && id != selected
		mobileFacts := !mobileManual && !pickerOnly && (mobileDetail || mobileSummary || mobileQueue) && v.Release.ID != "" && !placeholderSlot(v)
		if mobileFacts {
			v.Info = s.mobileReleaseFacts(t, v, pr)
		}
		catalogueDetail := streams && !batchDetail && pr.catalogueDetailKey == t.Key && v.Auto
		firstPlaceholderIndex := -1
		if catalogueDetail {
			v.Info, firstPlaceholderIndex = catalogueDetailEstimate(t, v.Info, v.Release.Info)
		}
		raw := v.Info
		file := libpath.DistinctMediaFile(displayPartFile(t, library, v), usedFiles)
		if !streams && !mobileSummary && v.Info.Estimated {
			// Older estimates may carry a planning rate without marking it
			// synthetic. List rows need evidence from the file or release.
			v.Info.SyntheticBitrate = true
		}
		v.Info = plexVersionDisplayMedia(v, t.Runtime)
		if mobileDetail || mobileSummary {
			// Older providers convey the mapped file rate in their media
			// facts, even when it is flagged as synthetic. Configured menus
			// use only a source rate or a rate derived from source bytes.
			if v.Info.BitrateKbps == 0 && mobileFacts && !configuredAuto {
				v.Info.BitrateKbps = raw.BitrateKbps
			}
			if video := v.Info.Video(); video != nil && video.Codec == "" && raw.Video() != nil {
				v.Info.Streams = slices.Clone(v.Info.Streams)
				v.Info.Video().Codec = raw.Video().Codec
			}
		}
		if webPickerOnly {
			v.Info = frontend.MediaInfo{Estimated: true, Duration: v.Info.Duration}
		} else if manualOffer && !mobileFacts {
			// The display projection already removes planning rates. Keep
			// any independently known source rate on the picker row.
			v.Info = frontend.MediaInfo{Estimated: true, Duration: v.Info.Duration, BitrateKbps: v.Info.BitrateKbps}
		} else if htmlTV {
			v.Info = s.tvVersionInfo(ctx, t, caps, v.Info, v.Release.Info.Height, !v.Auto)
		}
		v.Info = variantInfoForClient(v.Info, caps)
		if v.ID == frontend.MoreVersionsSelector && placeholderSlot(v) {
			label = quality.MoreVersionsLabel(pr.RowLocale)
		}
		m := buildMediaVariant(t, v, stamp, id, file, label)
		if !listedChoice && !plexWeb && streams && !batchDetail && pr.versionItemKey == t.Key && !v.Auto && m.VideoResolution == "" {
			// A named slot needs a resolution for the picker subtitle even
			// when its dimensions and streams are withheld until admission.
			if video := claimed.Video(); video != nil {
				m.VideoResolution = videoResolution(video.Width, video.Height)
			}
			if m.VideoResolution == "" {
				m.VideoResolution = videoResolution(0, v.Release.Info.Height)
			}
		}
		if !streams && !mobileSummary && v.Info.Estimated {
			// A list row: a picked release reports what its name and size
			// claim; a cold slot (no release yet) claims nothing.
			var claim *frontend.Release
			if !manualOffer && v.Release.ID != "" && !strings.HasPrefix(v.Release.ID, frontend.VersionSelectorPrefix) {
				claim = &v.Release
			}
			bitrate := m.Bitrate
			unprobedListMedia(&m, t, claim, htmlTV)
			if m.Bitrate == 0 {
				// The display rate can come from a selected file's size or
				// a release name or cached offer behind a lightweight slot.
				m.Bitrate = bitrate
			}
			m.Part[0].Bitrate = m.Bitrate
		}
		if webPickerOnly || mobileManual || listedChoice && !mobileFacts {
			// buildMedia supplies a default MKV container, even for an
			// empty estimate. A manual offer must leave it unset.
			m.Container = ""
			m.Part[0].Container = ""
		}
		if !mobileDetail && len(versions) == 1 && streams && !batchDetail && pr.versionItemKey == t.Key {
			m.Part[0].Bitrate = 0
		}
		if streams {
			if issuePlayID {
				m.Part[0].Key = s.playIDs.partKey(ik, m.ID, m.Part[0].Key, now)
			}
		}
		if mobileFacts || !listedChoice && (streams || !v.Info.Estimated && (playedSlot || probedAuto)) {
			facts := v.Info
			if streams && (!manualOffer || !facts.Estimated) {
				facts = s.withCachedSidecars(ctx, pr.User, t, facts, &v.Release)
			}
			var active *frontend.PlaySession
			if id == infoTarget || probedAuto {
				active = ps
			}
			slotSelection := stored
			if !streams {
				slotSelection = s.selections.get(pr.User.ID, int64(t.Key))
			}
			if active == nil && !slotSelection.audioSet {
				selector := v.ID
				if v.Auto && sameRelease {
					selector = resumedSelector
				}
				slotSelection = languageVersionSelection(slotSelection, facts, selector)
			}
			sel := resolveSelection(slotSelection, facts)
			if !mobileSummary {
				sel = s.mediaTrackSelection(ctx, pr, t, active, facts, slotSelection)
			}
			ik := streamIK
			if !streams {
				ik = playIdentityKey{}
			}
			m.Part[0].Stream = s.metadataStreams(t, ik, m.ID, facts, sel, pr, catalogueDetail, firstPlaceholderIndex, mobileFacts && facts.Estimated)
			projectSelectedAudio(&m, facts, sel, s.audioLanguages(pr.User), pr)
		}
		if id == selected {
			m.Selected = model.Ptr(true)
			m.Part[0].Selected = model.Ptr(true)
			if selectedChapterMedia != nil && !v.Info.Estimated && len(v.Info.Chapters) > 0 {
				*selectedChapterMedia = v.Info
			}
		}
		reserveMediaTitle(&m, usedLabels)
		applyMediaEdition(&m, label, labelVariant.MenuEdition)
		if compactMenu {
			if probedVideo && !labelVariant.FixedLabel && !listedChoice {
				labelVariant.Release.Info = probedReleaseInfo(labelVariant.Release, claimed, labelVariant.Info)
			}
			compactPlexVersionTitle(pr, t.Key, &m, labelVariant, compactLabels, webPickerOnly)
		}
		omitUnknownVersionStreamRates(&m)
		out = append(out, m)
	}
	// A settings list is issued only by detail/queue. Hubs and batch lookups
	// project the same configured slots without creating per-client flow rows.
	if streams && issuePlayID {
		s.playIDs.issueConfiguredSlots(ik, versions, now)
	}
	return out
}

// These Plex pickers append their own resolution to the Media title.
func compactPlexVersionMenu(pr *Request) bool {
	return plexAndroidClient(pr) || plexIOSClient(pr) || strings.EqualFold(pr.Product, "Plex for Apple TV") || strings.EqualFold(pr.Product, "Plex Web")
}

func (s *Server) webVideoEncodeDisabled(pr *Request, caps frontend.ClientCaps) bool {
	if !strings.EqualFold(pr.Product, "Plex Web") {
		return false
	}
	transcode := s.cfg().Transcode
	return caps.NoVideoTranscode || transcode.VideoTranscodingOff() || transcode.VideoEncodeBlocked()
}

func compactPlexVersionTitle(pr *Request, key frontend.RatingKey, m *model.Media, v frontend.ReleaseVariant, used map[string]bool, labelResolutionOnly bool) {
	resolution := ""
	if video := v.Info.Video(); !v.Info.Estimated && video != nil {
		resolution = videoResolution(video.Width, video.Height)
	}
	if !placeholderSlot(v) && v.Release.Info.Height == 0 {
		v.Release.Info.Height = quality.VersionReleaseInfo(v.Release.Name).Height
	}
	if resolution == "" {
		resolution = videoResolution(0, v.Release.Info.Height)
	}
	if resolution == "" {
		resolution = m.VideoResolution
	}
	if resolution == "" && !strings.EqualFold(pr.Product, "Plex Web") {
		// The native pickers otherwise append an empty resolution suffix.
		resolution = "unknown"
	}
	m.VideoResolution = resolution
	if labelResolutionOnly || (resolution == "4k" && strings.EqualFold(pr.Product, "Plex Web") && !v.Auto &&
		placeholderSlot(v) && v.Info.Estimated && !v.Info.HasPlayableMedia()) {
		// Web can show the tier in the title without using it for playback.
		m.VideoResolution = ""
	}
	if v.Availability == "" && v.Release.GrantedLocalFile() {
		v.Availability = frontend.VersionInstant
	}
	// When Web has no resolution field, the title carries the search tier.
	label := quality.CompactVersionMenuLabel(v, pr.RowLocale, m.VideoResolution, true, used)
	attr := "title"
	// iOS queues carry full source titles alongside the picker label.
	iosQueue := plexIOSClient(pr) && pr.versionFlowKey == key && pr.catalogueDetailKey != key
	if iosQueue {
		attr = "displayTitle"
	}
	hasLabel := false
	for i := range m.Extra {
		if m.Extra[i].Name == attr {
			hasLabel = true
		}
		if m.Extra[i].Name == attr || m.Extra[i].Name == "displayTitle" {
			m.Extra[i].Value = label
		}
	}
	if !hasLabel {
		m.Extra = append(m.Extra, model.A(attr, label))
	}
}

// The saved selector identifies a logical slot even if its current pick has
// changed. A concrete release choice can also be listed under a slot.
func playedSlotIndex(versions []frontend.ReleaseVariant, selector string, release frontend.Release) int {
	if at := slices.IndexFunc(versions, func(v frontend.ReleaseVariant) bool {
		return !v.Auto && (v.ID == selector || isReleaseChoice(v.ID) && v.ID == releaseChoicePrefix+selector)
	}); at >= 0 {
		return at
	}
	return slices.IndexFunc(versions, func(v frontend.ReleaseVariant) bool {
		return !v.Auto && release.ID != "" && v.Release.ID == release.ID &&
			v.Release.SelectedFileScope() == release.SelectedFileScope()
	})
}

func (s *Server) mobileReleaseFacts(t *frontend.Title, v frontend.ReleaseVariant, pr *Request) frontend.MediaInfo {
	info := v.Info
	video := info.Video()
	needsTracks := info.Estimated && (video == nil || video.Codec == "" || info.SyntheticVideoCodec ||
		!slices.ContainsFunc(info.Streams, func(st frontend.StreamInfo) bool { return st.Type == "audio" && st.Codec != "" }))
	needsRate := v.DisplayBitrateKbps(t.Runtime) <= 0 && info.BitrateKbps <= 0
	if !needsTracks && !needsRate && info.Container != "" {
		return info
	}
	if source, ok := s.svc().variants.(frontend.ReleaseMediaEstimator); ok {
		estimate := source.EstimateReleaseMedia(t, v.Release, s.audioLanguages(pr.User))
		if needsTracks && estimate.Video() != nil {
			info.Streams = estimate.Streams
			info.SyntheticVideoCodec = estimate.SyntheticVideoCodec
		}
		if needsRate {
			for _, st := range info.Streams {
				info.BitrateKbps += max(0, st.BitrateKbps)
			}
			if info.Estimated || info.BitrateKbps <= 0 {
				info.BitrateKbps, info.SyntheticBitrate = estimate.BitrateKbps, estimate.SyntheticBitrate
			}
		}
		if info.Container == "" {
			info.Container = estimate.Container
		}
	}
	return info
}

// Configured slots are not discovery snapshots. Their stable identities come
// from settings, while labels and current source facts may be refreshed.
func (p *playIdentities) issueConfiguredSlots(k playIdentityKey, vs []frontend.ReleaseVariant, now time.Time) {
	if !k.valid() {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	e := p.entryLocked(k, now)
	if e == nil {
		return
	}
	if e.frozen && e.configured && e.resolved {
		return
	}
	e.variants = cloneVariants(vs)
	e.configured = true
	e.resolved = true
	e.at = now
}

// extendFrozenAutoSlots completes the picker of a client that started on
// Auto with no other issued Media indices. A concurrent render may win.
func (p *playIdentities) extendFrozenAutoSlots(k playIdentityKey, tail []frontend.ReleaseVariant) []frontend.ReleaseVariant {
	p.mu.Lock()
	defer p.mu.Unlock()
	e := p.m[k]
	if e == nil || !e.frozen || e.admitting != 0 || !e.configured || !e.resolved ||
		len(e.variants) == 0 || !e.variants[0].Auto {
		return nil
	}
	if len(e.variants) == 1 {
		e.variants = append(e.variants, cloneVariants(tail)...)
	}
	return cloneVariants(e.variants)
}
