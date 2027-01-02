package plex

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/quality"
	"github.com/go-chi/chi/v5"
)

const (
	releaseChoicePrefix   = frontend.ReleaseChoicePrefix
	releaseHandlePrefix   = "release-handle:"
	releaseSearchInterval = 30 * time.Second
	releaseHandleTTL      = 5 * time.Minute
	maxReleaseHandles     = 8192
	releaseHandlePartBase = 500_000_000_000_000
	releaseChoiceWait     = 3 * time.Second
)

type releaseChoiceHandle struct {
	viewer  int64
	key     frontend.RatingKey
	release frontend.Release
	until   time.Time
	opening bool
	playID  string
}

type releaseChoices struct {
	mu          sync.Mutex
	searchAfter map[int64]time.Time
	handles     map[string]releaseChoiceHandle
}

func (p *releaseChoices) allowSearch(viewer int64, now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for id, until := range p.searchAfter {
		if !until.IsZero() && !now.Before(until) {
			delete(p.searchAfter, id)
		}
	}
	if _, exists := p.searchAfter[viewer]; exists {
		return false
	}
	if p.searchAfter == nil {
		p.searchAfter = make(map[int64]time.Time)
	}
	p.searchAfter[viewer] = time.Time{}
	return true
}

func (p *releaseChoices) finishSearch(viewer int64, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.searchAfter[viewer] = now.Add(releaseSearchInterval)
}

// The transient Part IDs use the unassigned kind-zero range. They cannot
// collide with rating keys or the durable variant ID registry.
func (p *releaseChoices) issueHandles(viewer int64, key frontend.RatingKey, choices []frontend.ReleaseVariant, now time.Time) ([]int64, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for id, h := range p.handles {
		if !h.opening && !now.Before(h.until) {
			delete(p.handles, id)
		}
	}
	if len(p.handles)+len(choices) > maxReleaseHandles {
		return nil, false
	}
	if p.handles == nil {
		p.handles = make(map[string]releaseChoiceHandle)
	}
	parts := make([]int64, len(choices))
	for i, v := range choices {
		if v.Availability == frontend.VersionUnavailable {
			continue
		}
		for {
			var random [8]byte
			rand.Read(random[:])
			id := int64(binary.LittleEndian.Uint64(random[:])%releaseHandlePartBase) + releaseHandlePartBase
			selector := releaseHandleSelector(id)
			if _, taken := p.handles[selector]; taken {
				continue
			}
			p.handles[selector] = releaseChoiceHandle{viewer: viewer, key: key, release: v.Release, until: now.Add(releaseHandleTTL)}
			parts[i] = id
			break
		}
	}
	return parts, true
}

func releaseHandleSelector(part int64) string {
	return releaseHandlePrefix + strconv.FormatInt(part, 10)
}

func (p *releaseChoices) partHandle(part int64) (frontend.RatingKey, string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	selector := releaseHandleSelector(part)
	h, ok := p.handles[selector]
	return h.key, selector, ok
}

// A handle may open a single source session. Pending preparation may be
// retried, and subsequent range reads may continue that admitted session.
func (p *releaseChoices) handle(id string, viewer int64, key frontend.RatingKey, now time.Time, open bool) (releaseChoiceHandle, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	h, ok := p.handles[id]
	if !ok || viewer != h.viewer || key != h.key || (!h.opening && !now.Before(h.until)) {
		return releaseChoiceHandle{}, frontend.ErrNotFound
	}
	if open {
		if h.playID != "" {
			return releaseChoiceHandle{}, frontend.ErrVersionUnavailable
		}
		if h.opening {
			return releaseChoiceHandle{}, &releaseChoicePreparing{err: frontend.ErrPreparing}
		}
		h.opening = true
		p.handles[id] = h
	}
	return h, nil
}

func (p *releaseChoices) finish(id, playID string, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	h := p.handles[id]
	h.opening = false
	if playID != "" {
		h.playID = playID
		h.until = now.Add(playIdentityTTL)
	}
	p.handles[id] = h
}

func (p *releaseChoices) continuePlay(id, playID string, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if h, ok := p.handles[id]; ok && h.playID == playID {
		h.until = now.Add(playIdentityTTL)
		p.handles[id] = h
	}
}

func (s *Server) canChooseRelease(u *frontend.User) bool {
	policy, ok := s.policy().(frontend.ReleaseChoicePolicy)
	return ok && policy.CanChooseRelease(u)
}

func (s *Server) choiceTitle(ctx context.Context, pr *Request, key frontend.RatingKey) (*frontend.Title, error) {
	if !s.canChooseRelease(pr.User) {
		return nil, frontend.ErrUnauthorized
	}
	if s.isExpKindKey(key) || (key.Kind() != frontend.KindMovie && key.Kind() != frontend.KindEpisode) {
		return nil, frontend.ErrNotFound
	}
	t, err := s.metadataTitle(ctx, pr, key)
	if err != nil || t == nil || t.IsFutureRelease(s.now()) || !s.pluginAwarePlayable(ctx, pr.User, t) {
		return nil, frontend.ErrNotFound
	}
	if p, ok := s.policy().(frontend.PlaybackAccessPolicy); ok && !p.CanPlay(pr.User, pr.ClientCaps(0).Remote, s.now()) {
		return nil, frontend.ErrUnauthorized
	}
	return t, nil
}

func (s *Server) releaseChoiceCaps(pr *Request, key frontend.RatingKey) frontend.ClientCaps {
	caps := s.clientCapsForKey(pr, key)
	if s.cfg().Transcode.VideoTranscodingOff() {
		caps.NoVideoTranscode = true
	}
	if policy, ok := s.policy().(frontend.BitrateAccessPolicy); ok {
		if limit := policy.BitrateLimit(pr.User); limit > 0 && (caps.MaxBitrateKbps == 0 || limit < caps.MaxBitrateKbps) {
			caps.MaxBitrateKbps = limit
			caps.DefaultRemoteBitrate = false
		}
	}
	return caps
}

type listedReleaseChoice struct {
	Name         string                       `json:"name"`
	Label        string                       `json:"label"`
	Quality      string                       `json:"quality"`
	Size         int64                        `json:"size"`
	Source       frontend.Source              `json:"source"`
	Protocol     string                       `json:"protocol"`
	Cached       bool                         `json:"cached"`
	Availability frontend.VersionAvailability `json:"availability"`
	PartKey      string                       `json:"partKey,omitempty"`
}

func (s *Server) handleReleaseChoices(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	pr := FromContext(ctx)
	raw, err := strconv.ParseInt(chi.URLParam(r, "key"), 10, 64)
	source, ok := s.svc().variants.(frontend.ReleaseChoiceSource)
	if err != nil || !ok {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	key := frontend.RatingKey(raw)
	t, err := s.choiceTitle(ctx, pr, key)
	if err != nil {
		if errors.Is(err, frontend.ErrUnauthorized) {
			writeHTTPError(w, http.StatusForbidden)
			return
		}
		s.writeErr(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	live := s.releaseChoices.allowSearch(pr.User.ID, s.now())
	req := frontend.ResolveRequest{Title: t, Client: s.releaseChoiceCaps(pr, key), User: pr.User}
	choices, err := source.ReleaseChoices(frontend.WithLocalResponse(ctx), req, live)
	if live {
		s.releaseChoices.finishSearch(pr.User.ID, s.now())
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	now := s.now()
	until := now.Add(releaseHandleTTL)
	parts, ok := s.releaseChoices.issueHandles(pr.User.ID, key, choices, now)
	if !ok {
		frontend.SetPlaybackRetry(w, "release_list_busy", 30)
		writeHTTPError(w, http.StatusServiceUnavailable)
		return
	}
	rows := make([]listedReleaseChoice, len(choices))
	for i, v := range choices {
		rows[i] = listedReleaseChoice{Name: v.Release.Name, Label: quality.VariantLabel(v), Quality: quality.VersionQualityLabel(v.Release, v.Info),
			Size: quality.VersionPayloadSize(v.Release.Size, v.Info), Source: v.Release.Info.Source, Protocol: v.Release.Protocol,
			Cached: releaseChoiceCached(v), Availability: v.Availability}
		if parts[i] != 0 {
			rows[i].PartKey = mediaPartKey(parts[i], 1, v.Info)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		Releases          []listedReleaseChoice `json:"releases"`
		ExpiresAt         time.Time             `json:"expiresAt"`
		LiveSearchAllowed bool                  `json:"liveSearchAllowed"`
	}{rows, until, live})
}

func releaseChoiceCached(v frontend.ReleaseVariant) bool {
	return v.Availability == frontend.VersionInstant || v.Availability == frontend.VersionCached
}

func isReleaseChoice(selector string) bool {
	return strings.HasPrefix(selector, releaseChoicePrefix) || strings.HasPrefix(selector, releaseHandlePrefix)
}

func isVaultPackChoice(selector string) bool {
	id, stock := strings.CutPrefix(selector, releaseChoicePrefix)
	return stock && frontend.IsVaultPack(id)
}

func (s *Server) appendReleaseChoices(ctx context.Context, pr *Request, t *frontend.Title, req frontend.ResolveRequest, versions []frontend.ReleaseVariant) []frontend.ReleaseVariant {
	if len(versions) > 0 && versions[0].FixedLabel {
		return versions
	}
	source, ok := s.svc().variants.(frontend.ReleaseChoiceSource)
	if !ok || s.variantIDs == nil || !s.canChooseRelease(pr.User) || t.IsFutureRelease(s.now()) || !s.playableTitle(ctx, pr.User, t) {
		return versions
	}
	if p, ok := s.policy().(frontend.PlaybackAccessPolicy); ok && !p.CanPlay(pr.User, pr.ClientCaps(0).Remote, s.now()) {
		return versions
	}
	req.Client = s.releaseChoiceCaps(pr, t.Key)
	choices, err := source.ReleaseChoices(frontend.WithMenuChoices(frontend.WithLocalResponse(ctx)), req, false)
	if err != nil {
		return versions
	}
	out := mergePlexReleaseChoices(versions, choices, pr, t.Type == frontend.TypeEpisode)
	if pr.detailRefillRequested && !slices.ContainsFunc(choices, playableReleaseChoice) {
		s.watchVariants(pr, t)
	}
	return out
}

// The Media list carries at most this many exact-release rows for each cut,
// and at most maxReleaseChoiceRows in all. A title's search can hold hundreds
// of eligible releases; every one of them stays listed, with its own Part,
// on the release list (handleReleaseChoices).
const (
	maxReleaseChoiceRowsPerEdition = 3
	maxReleaseChoiceRows           = frontend.MaxVariants
)

// compareMenuCuts puts the standard cut first and the other cuts by name.
func compareMenuCuts(a, b string) int {
	if sa, sb := a == quality.StandardEdition, b == quality.StandardEdition; sa != sb {
		if sa {
			return -1
		}
		return 1
	}
	return strings.Compare(a, b)
}

// Auto and the configured choices keep their selectors. A listing for a file
// already offered by an explicit slot adds no duplicate row, while upgrading
// and agreeing on readiness across matching copies. New rows are bounded per
// cut and carry their cut when the title lists more than one. They come after
// every row the resolver listed, so they never move one.
//
// A Plex app names a version by its position, so the rows follow the title's
// release set only (MenuRank, the resolver's stable order over that set),
// never readiness: a copy becoming ready, a play or a background check moves
// no row. The bounds admit the first members in that order, so a release
// joining or leaving the set changes only rows behind its own place.
//
// A member is listed whatever its readiness or health, so a release that a
// check rejects for a while never hands its row to the next one.
//
// A listing never folds into Auto. Auto moves with the viewer's remembered
// pick, the last Auto play and the resume source; an exact row that
// disappeared whenever Auto played its file would hand its position to the
// next release, and a Plex app's kept mediaIndex would open that one. Auto
// takes the matching copy's readiness only.
//
// A choice the resolver marks AlwaysListed (the owner's pin, the viewer's
// remembered pick, the release being resumed) is always listed: in its place
// when the bounds admit it, else after every other row. Until the release
// set is known (MenuKnown: its search has completed) only the members that
// lead its order whatever the search finds are listed, so a cold list never
// puts a row where a warm list lists another; Auto presents the viewer's
// own pick meanwhile. A source that does not rank its choices (MenuRanked
// unset: a plugin's versions) is listed in its own order.
func mergePlexReleaseChoices(versions, choices []frontend.ReleaseVariant, pr *Request, episode bool) []frontend.ReleaseVariant {
	out := append([]frontend.ReleaseVariant(nil), versions...)
	reserved := func(v frontend.ReleaseVariant) bool { return v.AlwaysListed }
	known := slices.ContainsFunc(choices, func(v frontend.ReleaseVariant) bool { return v.MenuKnown })
	if !slices.ContainsFunc(choices, func(v frontend.ReleaseVariant) bool { return v.MenuRanked }) {
		// A source that does not rank its choices (a plugin's versions)
		// lists them in its own order.
		choices = slices.Clone(choices)
		for i := range choices {
			choices[i].MenuRank = i + 1
		}
		known = true
	}
	var members, extras []frontend.ReleaseVariant
	for _, v := range choices {
		switch {
		case v.MenuRank > 0:
			members = append(members, v)
		case reserved(v) && known:
			extras = append(extras, v)
		}
	}
	// Each cut's rows stay together, the standard cut first: a release's
	// cut is a fact of its descriptor, so this order moves no row either.
	slices.SortStableFunc(members, func(a, b frontend.ReleaseVariant) int {
		if c := compareMenuCuts(quality.MenuEdition(a.Release), quality.MenuEdition(b.Release)); c != 0 {
			return c
		}
		return cmp.Compare(a.MenuRank, b.MenuRank)
	})
	choices = append(members, extras...)
	cuts := map[string]bool{}
	for _, v := range out {
		if v.MenuEdition != "" {
			cuts[v.MenuEdition] = true
		}
	}
	for _, v := range choices {
		if v.Release.ID != "" {
			cuts[quality.MenuEdition(v.Release)] = true
		}
	}
	labelCuts := len(cuts) > 1
	perCut := map[string]int{}
	added := 0
	var packChoices map[string]bool
	eligible := func(v frontend.ReleaseVariant) bool {
		return v.Release.ID != "" && !placeholderSlot(v) &&
			v.ID != frontend.MoreVersionsSelector &&
			frontend.VersionSlotLanguage(v.ID) == ""
	}
	files := map[string][]int{}
	addIndex := func(key string, idx int) {
		if !slices.Contains(files[key], idx) {
			files[key] = append(files[key], idx)
		}
	}
	for i, v := range out {
		if eligible(v) && !v.Auto {
			for _, key := range plexReleaseFileKeys(v.Release) {
				addIndex(key, i)
			}
		}
	}
	autoAt := -1
	var autoKeys []string
	if len(out) > 0 && out[0].Auto && eligible(out[0]) {
		autoAt, autoKeys = 0, plexReleaseFileKeys(out[0].Release)
	}
	readyWord := releaseChoiceReadyLabel(pr)
	var refusedReserved []frontend.ReleaseVariant
	admit := func(v frontend.ReleaseVariant, bounded bool) {
		// A member of the set is listed whatever its readiness: a release
		// that a check now rejects keeps its row (playing it fails over to
		// an equivalent copy, or says it is unavailable), so its position
		// never passes to the next release.
		if v.Release.ID == "" || !bounded && !playableReleaseChoice(v) {
			return
		}
		// The first choice from an episode's vault pack carries the pack's ID.
		id := v.Release.ID
		if pack := frontend.VaultPack(v.Release); episode && pack != "" && !packChoices[pack] {
			if packChoices == nil {
				packChoices = make(map[string]bool)
			}
			packChoices[pack] = true
			id = pack
		}
		v.ID = releaseChoicePrefix + id
		if releaseChoiceCached(v) && readyWord != "" {
			v.Label += " · " + readyWord
		}
		keys := plexReleaseFileKeys(v.Release)
		if autoAt >= 0 && plexVersionReadiness(v.Availability) > plexVersionReadiness(out[autoAt].Availability) &&
			(slices.ContainsFunc(keys, func(k string) bool { return slices.Contains(autoKeys, k) }) ||
				quality.SameReleaseCopy(out[autoAt].Release, v.Release)) {
			if out[autoAt].Info.Estimated && !v.Info.Estimated {
				out[autoAt].Info = v.Info
			}
			out[autoAt].Availability, out[autoAt].AvailabilityNote = v.Availability, v.AvailabilityNote
		}
		var matches []int
		for _, key := range keys {
			for _, at := range files[key] {
				if !slices.Contains(matches, at) {
					matches = append(matches, at)
				}
			}
		}
		for j, prior := range out {
			if !slices.Contains(matches, j) && eligible(prior) && !prior.Auto && quality.SameReleaseCopy(prior.Release, v.Release) {
				matches = append(matches, j)
			}
		}
		if len(matches) == 0 {
			cut := quality.MenuEdition(v.Release)
			if bounded {
				if added >= maxReleaseChoiceRows || perCut[cut] >= maxReleaseChoiceRowsPerEdition {
					if reserved(v) && known {
						refusedReserved = append(refusedReserved, v)
					}
					return
				}
				added++
				perCut[cut]++
			}
			if labelCuts {
				v.MenuEdition = cut
			}
			at := len(out)
			out = append(out, v)
			for _, key := range keys {
				addIndex(key, at)
			}
			return
		}
		for _, at := range matches {
			if plexVersionReadiness(v.Availability) > plexVersionReadiness(out[at].Availability) {
				if out[at].Auto {
					if out[at].Info.Estimated && !v.Info.Estimated {
						out[at].Info = v.Info
					}
					out[at].Availability, out[at].AvailabilityNote = v.Availability, v.AvailabilityNote
				} else if isReleaseChoice(out[at].ID) {
					// The row keeps the cut and size it was listed with, so
					// a readier copy of its file does not move it.
					edition, size, height := out[at].MenuEdition, out[at].Release.Size, out[at].Release.Info.Height
					out[at] = v
					out[at].MenuEdition = edition
					keepListedSortFacts(&out[at].Release, size, height)
				} else if out[at].ID == out[at].Release.ID {
					// A row named by its release (an edition row) keeps that
					// identity: its Media and Part ids are keyed by it. Like
					// Auto, it takes the readier copy's readiness only.
					if out[at].Info.Estimated && !v.Info.Estimated {
						out[at].Info = v.Info
					}
					out[at].Availability, out[at].AvailabilityNote = v.Availability, v.AvailabilityNote
				} else {
					// Keep a configured selector and any probe for this file,
					// the size and tier the row is ordered by, and the
					// release its Media and Part ids were issued for.
					if out[at].Info.Estimated {
						out[at].Info = v.Info
					}
					if out[at].PartRelease == "" {
						out[at].PartRelease = out[at].Release.ID
					}
					size, height := out[at].Release.Size, out[at].Release.Info.Height
					out[at].Release = v.Release
					keepListedSortFacts(&out[at].Release, size, height)
					out[at].Availability, out[at].AvailabilityNote = v.Availability, v.AvailabilityNote
				}
			}
			for _, key := range keys {
				addIndex(key, at)
			}
		}
	}
	for _, v := range members {
		admit(v, true)
	}
	// Reserved releases the bounds refused, then reserved releases outside
	// the set, follow every other row.
	for _, v := range slices.Concat(refusedReserved, extras) {
		admit(v, false)
	}
	syncPlexVersionAvailability(out)
	return out
}

// keepListedSortFacts keeps the size and resolution a row was listed with
// when a readier copy of the same file takes its place. Plex menus order rows
// by those facts, and the copies can report them differently.
func keepListedSortFacts(rel *frontend.Release, size int64, height int) {
	if size > 0 {
		rel.Size = size
	}
	if height > 0 && rel.Info.Height == 0 {
		rel.Info.Height = height
	}
}

func syncPlexVersionAvailability(versions []frontend.ReleaseVariant) {
	if len(versions) < 2 {
		return
	}
	sharesKey := func(a, b []string) bool {
		for _, k := range a {
			if slices.Contains(b, k) {
				return true
			}
		}
		return false
	}
	fileKeys := make([][]string, len(versions))
	for i, v := range versions {
		if v.Release.ID != "" && !placeholderSlot(v) {
			fileKeys[i] = plexReleaseFileKeys(v.Release)
		}
	}
	for i := range versions {
		if len(fileKeys[i]) == 0 && (versions[i].Release.ID == "" || placeholderSlot(versions[i])) {
			continue
		}
		for j := i + 1; j < len(versions); j++ {
			if versions[j].Release.ID == "" || placeholderSlot(versions[j]) {
				continue
			}
			if !sharesKey(fileKeys[i], fileKeys[j]) && !quality.SameReleaseCopy(versions[i].Release, versions[j].Release) {
				continue
			}
			ri, rj := plexVersionReadiness(versions[i].Availability), plexVersionReadiness(versions[j].Availability)
			if ri > rj {
				versions[j].Availability, versions[j].AvailabilityNote = versions[i].Availability, versions[i].AvailabilityNote
			} else if rj > ri {
				versions[i].Availability, versions[i].AvailabilityNote = versions[j].Availability, versions[j].AvailabilityNote
			}
		}
	}
}

func playableReleaseChoice(v frontend.ReleaseVariant) bool {
	return v.Release.ID != "" && v.Availability != frontend.VersionUnavailable
}

func plexReleaseFileKeys(r frontend.Release) []string {
	var keys []string
	for _, key := range [...]struct{ kind, value string }{
		{"release", r.ID}, {"torrent", r.TorrentInfoHash()}, {"content", r.ContentID},
		{"descriptor", r.SourceHash}, {"local", r.LocalFileIdentity}, {"stream", r.StreamURL},
	} {
		if key.value != "" {
			keys = append(keys, r.ScopedContentID(key.kind+":"+key.value))
		}
	}
	return keys
}

func plexVersionReadiness(availability frontend.VersionAvailability) int {
	switch availability {
	case frontend.VersionInstant:
		return 3
	case frontend.VersionCached:
		return 2
	case frontend.VersionFetch:
		return 1
	default:
		return 0
	}
}

func (s *Server) prepareReleaseChoice(ctx context.Context, pr *Request, key frontend.RatingKey, caps frontend.ClientCaps, selector string, allowFallback bool) (*frontend.PlaySession, error) {
	ctx = frontend.WithPress(ctx)
	t, err := s.choiceTitle(ctx, pr, key)
	if err != nil {
		return nil, err
	}
	if !allowFallback || !strings.HasPrefix(selector, releaseChoicePrefix) {
		return s.openReleaseChoice(ctx, pr, t, caps, selector, nil, releaseChoiceWait)
	}
	ik := s.playIdentityFor(pr, key)
	if ps := s.playWhatGaveWay(ctx, pr, t, caps, selector); ps != nil {
		return ps, nil
	}
	ready := s.readyInstead(ik, selector)
	pressed := s.pickedPresses.began(pressKey{ik, selector}, 0, pr.SessionID, time.Now())
	defer s.pickedPresses.end(pressKey{ik, selector})
	pickCtx, cancel := s.withPickedPatience(ctx, pr, key, caps, pressed, len(ready) > 0)
	defer cancel()
	ps, err := s.openReleaseChoice(pickCtx, pr, t, caps, selector, nil, 0)
	if err == nil || ctx.Err() != nil || pickCtx.Err() == nil && !frontend.VersionGivesWay(err) {
		return ps, err
	}
	return s.playNearestVersion(ctx, pr, t, caps, selector, pressed, ready, err)
}

// playNearestVersion plays another version when no copy of the one behind selector
// opened: one press of Play ends in an error only when nothing plays at all. The app
// may have chosen that version itself, from the facts in the list. ready are the other
// versions that are known to be at hand.
func (s *Server) playNearestVersion(ctx context.Context, pr *Request, t *frontend.Title, caps frontend.ClientCaps, selector string, pressed *frontend.PickedPress, ready []frontend.ReleaseVariant, err error) (*frontend.PlaySession, error) {
	// Keep the chosen Media and Part IDs. Auto can consume the tap's
	// prepared source and the admission binds those IDs to that release.
	if !frontend.IsPlaybackProbe(ctx) {
		ctx = frontend.WithExplicitPlay(ctx)
	}
	if ctx.Err() == nil && s.noteSilentPick(pr, t.Key, caps, selector, err) {
		ctx = frontend.WithSilentCopy(ctx)
	}
	ctx = frontend.WithTriedVersion(ctx, s.pickedRelease(s.playIdentityFor(pr, t.Key), selector).ID)
	if ps := s.openCopyInstead(ctx, pr, t, caps, selector, pressed, ready, err); ps != nil {
		return ps, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.log.Info("plex: listed release unavailable, playing auto version", "key", t.Key, "selector", selector, "err", err)
	ps, err := s.prepareForRelease(ctx, pr.User, t.Key, caps, "", false)
	if err == nil {
		s.pickedPresses.remember(pressKey{s.playIdentityFor(pr, t.Key), selector}, "", pr.SessionID, time.Now())
	}
	return ps, err
}

// playWhatGaveWay opens what took over when this press asked before, or nil.
func (s *Server) playWhatGaveWay(ctx context.Context, pr *Request, t *frontend.Title, caps frontend.ClientCaps, selector string) *frontend.PlaySession {
	k := pressKey{s.playIdentityFor(pr, t.Key), selector}
	copy, ok := s.pickedPresses.instead(k, pr.SessionID, time.Now())
	if !ok {
		return nil
	}
	if !frontend.IsPlaybackProbe(ctx) {
		ctx = frontend.WithExplicitPlay(ctx)
	}
	var ps *frontend.PlaySession
	var err error
	if copy == "" {
		ps, err = s.prepareForRelease(ctx, pr.User, t.Key, caps, "", false)
	} else {
		ps, err = s.openReleaseChoice(ctx, pr, t, caps, releaseChoicePrefix+copy, nil, releaseChoiceWait)
	}
	if err != nil {
		s.pickedPresses.forget(k)
		return nil
	}
	return ps
}

// maxCopiesInstead is how many other copies of the picked resolution may fail to
// open before a lower one.
const maxCopiesInstead = 2

// copyInsteadWait is what all of them together may take. The viewer waits, and
// Auto is still to come.
var copyInsteadWait = 6 * time.Second

// silentCopyWait is what one of them gets to send something in a title whose copies hang.
const silentCopyWait = 1500 * time.Millisecond

// openCopyInstead opens another copy when the picked release failed with err.
// It returns nil when none opens in time, whatever the reason: Auto comes next
// and says what the viewer has to know. While a copy is known to be ready, others are
// tried only within the time the picked one had.
func (s *Server) openCopyInstead(ctx context.Context, pr *Request, t *frontend.Title, caps frontend.ClientCaps, selector string, pressed *frontend.PickedPress, ready []frontend.ReleaseVariant, err error) *frontend.PlaySession {
	ctx, cancel := context.WithTimeout(ctx, copyInsteadWait)
	defer cancel()
	atHand := make(map[string]bool)
	for _, row := range ready {
		atHand[row.Release.ID] = true
	}
	// Copies of this title sent nothing before: one more gets a moment, at best one that
	// is at hand. Then Auto opens several beside each other.
	silent := frontend.HasSilentCopy(ctx) || s.copySilent(pr, t.Key, caps)
	triedOne := false
	dead := make(map[string]bool)
	try := func(id string, languages []string) *frontend.PlaySession {
		wait := releaseChoiceWait
		if len(ready) > 0 && !atHand[id] {
			if wait = min(wait, pickedSilentWait-pressed.Took(time.Now())); wait <= 0 {
				return nil
			}
		}
		if silent && (triedOne || len(ready) > 0 && !atHand[id]) {
			return nil
		}
		triedOne = true
		ctx := ctx
		if silent {
			var end context.CancelFunc
			ctx, end = s.limitPress(ctx, pr, t.Key, caps, frontend.NewPickedPress(time.Now()), silentCopyWait, wait)
			defer end()
		}
		ps, other := s.openReleaseChoice(ctx, pr, t, caps, releaseChoicePrefix+id, languages, wait)
		if other == nil {
			s.log.Info("plex: listed release unavailable, playing another copy", "key", t.Key, "selector", selector, "copy", id, "err", err)
			s.pickedPresses.remember(pressKey{s.playIdentityFor(pr, t.Key), selector}, id, pr.SessionID, time.Now())
			return ps
		}
		dead[id] = true
		if errors.Is(other, errCopyLanguage) {
			s.log.Info("plex: copy has no audio in the wanted languages", "key", t.Key, "copy", id, "languages", languages)
			dead[id] = false
		}
		return nil
	}
	open := func(copies copiesInstead) *frontend.PlaySession {
		for _, tier := range []struct {
			ids []string
			max int
		}{{copies.same, maxCopiesInstead}, {copies.lower, 1}} {
			failed := 0
			for _, id := range tier.ids {
				if failed == tier.max || ctx.Err() != nil {
					break
				}
				if dead[id] {
					continue
				}
				if ps := try(id, copies.languages); ps != nil {
					return ps
				}
				if dead[id] {
					failed++
				}
			}
		}
		return nil
	}
	copies := s.copiesInsteadOf(ctx, pr, t, caps, selector, "")
	if ps := open(copies); ps != nil {
		return ps
	}
	// No copy speaks the viewer's language: the one the title was made in is
	// better than Auto's file, which this device may not play at all.
	if t.Language != "" && len(copies.languages) > 0 && !slices.Contains(copies.languages, t.Language) && ctx.Err() == nil {
		if ps := open(s.copiesInsteadOf(ctx, pr, t, caps, selector, t.Language)); ps != nil {
			return ps
		}
	}
	// Auto looks for the best copy again and can meet the next broken one. What lies
	// ready goes first, Auto's own before the others.
	failed := 0
	for _, row := range ready {
		if _, tried := dead[row.Release.ID]; tried || failed == maxCopiesInstead || ctx.Err() != nil {
			continue
		}
		languages := copies.languages
		if row.Auto {
			languages = nil
		} else if !speaksOneOf(row.Info, languages) {
			continue
		}
		if ps := try(row.Release.ID, languages); ps != nil {
			return ps
		}
		failed++
	}
	return nil
}

// copiesInstead are the known copies to try when the picked release cannot be
// opened, best first: others of its resolution, those of the same cut before the
// rest, then those of the next lower one. Who picks 1080p often cannot play the 4K
// file that Auto takes. Where Auto's file is no larger than the picked one, Auto
// comes right after the same cut.
type copiesInstead struct {
	same, lower []string
	languages   []string // the audio a copy needs one of
}

// copiesInsteadOf lists them by the viewer's languages, and by also unless it is empty.
func (s *Server) copiesInsteadOf(ctx context.Context, pr *Request, t *frontend.Title, caps frontend.ClientCaps, selector, also string) copiesInstead {
	source, ok := s.svc().variants.(frontend.ReleaseChoiceSource)
	if !ok {
		return copiesInstead{}
	}
	id, picked, cut := strings.TrimPrefix(selector, releaseChoicePrefix), 0, ""
	var pickedInfo frontend.MediaInfo
	auto := 0 // the resolution of Auto's file, 0 when it is not known
	if rows := s.playIDs.issued(s.playIdentityFor(pr, t.Key), s.now()); len(rows) > 0 && rows[0].Auto && !placeholderSlot(rows[0]) {
		auto = rows[0].Release.Info.ResolutionTier()
	}
	named := false // the picked release's own name tells its languages
	if offer, issued := s.issuedVersion(s.playIdentityFor(pr, t.Key), selector); issued {
		picked, pickedInfo, named = offer.Release.Info.ResolutionTier(), offer.Info, len(offer.Release.Info.Languages) > 0
		id, cut = offer.Release.ID, quality.MenuEdition(offer.Release)
	} else if release, found := source.LookupReleaseChoice(ctx, t.Key, id); found {
		picked, named = release.Info.ResolutionTier(), len(release.Info.Languages) > 0
		cut = quality.MenuEdition(release)
	}
	choices, err := source.ReleaseChoices(frontend.WithLocalResponse(ctx), frontend.ResolveRequest{Title: t, Client: caps, User: pr.User}, false)
	if picked == 0 || err != nil {
		return copiesInstead{}
	}
	if len(pickedInfo.Streams) == 0 {
		if i := slices.IndexFunc(choices, func(v frontend.ReleaseVariant) bool { return v.Release.ID == id }); i >= 0 {
			pickedInfo = choices[i].Info
		}
	}
	out := copiesInstead{languages: slices.Clone(s.audioLanguages(pr.User))}
	if (named || !pickedInfo.Estimated) && !speaksOneOf(pickedInfo, out.languages) {
		// The viewer picked another language on purpose: that one will do too. A
		// name that tells none only lets us guess the original one.
		for _, st := range pickedInfo.Streams {
			if st.Type == "audio" {
				out.languages = append(out.languages, st.Language)
			}
		}
	}
	if also != "" {
		out.languages = append(out.languages, also)
	}
	sameCut := func(v frontend.ReleaseVariant) bool { return quality.MenuEdition(v.Release) == cut }
	choices = append(slices.DeleteFunc(slices.Clone(choices), func(v frontend.ReleaseVariant) bool { return !sameCut(v) }),
		slices.DeleteFunc(slices.Clone(choices), sameCut)...)
	lower := 0
	for _, choice := range choices {
		height := choice.Release.Info.ResolutionTier()
		if !playableReleaseChoice(choice) || choice.Release.ID == id || !speaksOneOf(choice.Info, out.languages) {
			continue
		}
		switch {
		case height == picked && auto == picked && !sameCut(choice):
			// Auto's file is as good as any of these.
		case height == picked:
			out.same = append(out.same, choice.Release.ID)
		case height < picked && auto > 0 && auto <= picked:
		case height < picked && height > lower:
			lower, out.lower = height, []string{choice.Release.ID}
		case height == lower && lower > 0:
			out.lower = append(out.lower, choice.Release.ID)
		}
	}
	return out
}

// errCopyLanguage refuses a file whose name promised more than it holds:
// "MULTi" can be dubs only.
var errCopyLanguage = fmt.Errorf("the copy has none of the wanted audio languages: %w", frontend.ErrVersionUnavailable)

// speaksOneOf reports whether info has audio in one of languages. A track
// without a language may be any of them, and no known audio rules nothing out.
func speaksOneOf(info frontend.MediaInfo, languages []string) bool {
	audio := false
	for _, st := range info.Streams {
		if st.Type != "audio" {
			continue
		}
		if st.Language == "" || st.Language == "und" {
			return true
		}
		audio = true
	}
	return !audio || len(languages) == 0 || slices.ContainsFunc(languages, func(lang string) bool {
		return frontend.AudioPositionForLanguage(info, lang) >= 0
	})
}

// openReleaseChoice opens the listed release behind selector. With languages it
// refuses a file that has audio in none of them.
func (s *Server) openReleaseChoice(ctx context.Context, pr *Request, t *frontend.Title, caps frontend.ClientCaps, selector string, languages []string, wait time.Duration) (*frontend.PlaySession, error) {
	key := t.Key
	source, ok := s.svc().variants.(frontend.ReleaseChoiceSource)
	if !ok {
		return nil, frontend.ErrVersionUnavailable
	}
	var release frontend.Release
	var playID string
	if id, stock := strings.CutPrefix(selector, releaseChoicePrefix); stock {
		if offer, found := s.issuedVersion(s.playIdentityFor(pr, key), selector); frontend.IsVaultPack(id) && found && frontend.VaultPack(offer.Release) == id {
			release = offer.Release
		} else if frontend.IsVaultPack(id) {
			// Reapply the current episode numbering to the stored descriptor.
			// A Part binding identifies the pack, while the release still
			// carries the file target and the evidence needed to open it.
			req := frontend.ResolveRequest{Title: t, Client: caps, User: pr.User}
			choices, err := source.ReleaseChoices(frontend.WithLocalResponse(ctx), req, false)
			if err != nil {
				return nil, err
			}
			i := slices.IndexFunc(choices, func(v frontend.ReleaseVariant) bool {
				return v.Availability != frontend.VersionUnavailable && frontend.VaultPack(v.Release) == id
			})
			if i < 0 {
				return nil, frontend.ErrVersionUnavailable
			}
			release = choices[i].Release
		} else {
			release, ok = source.LookupReleaseChoice(frontend.WithExplicitPlay(ctx), key, id)
			if !ok {
				return nil, frontend.ErrVersionUnavailable
			}
		}
	} else {
		admit := !frontend.PrerollPreparation(ctx)
		h, err := s.releaseChoices.handle(selector, pr.User.ID, key, s.now(), admit)
		if err != nil {
			return nil, err
		}
		if admit {
			defer func() { s.releaseChoices.finish(selector, playID, s.now()) }()
		}
		release = h.release
	}
	req := frontend.ResolveRequest{Title: t, Client: caps, User: pr.User}
	if err := source.CheckReleaseChoice(ctx, req, release, frontend.MediaInfo{}); err != nil {
		return nil, err
	}
	if !frontend.IsPlaybackProbe(ctx) {
		ctx = frontend.WithExplicitPlay(ctx)
	}
	ctx = frontend.WithExactReleaseChoice(ctx, release)
	check := func(ctx context.Context, opened frontend.Release, info frontend.MediaInfo) error {
		if opened.ID != release.ID {
			return frontend.ErrVersionUnavailable
		}
		if !speaksOneOf(info, languages) {
			return errCopyLanguage
		}
		return source.CheckReleaseChoice(ctx, req, opened, info)
	}
	ctx = frontend.WithSourceCheck(ctx, check)
	// Payload fetches, archive validation and provider queues can all
	// outlast the app's wait. Keep preparing the exact release for a retry.
	ps, err := s.plexSources().Prepare(ctx, pr.User, key, caps, release.ID, true, wait)
	if err != nil {
		if code, _, _ := frontend.PlaybackPending(err); code != "" {
			return nil, &releaseChoicePreparing{err: err}
		}
		return nil, err
	}
	if ps == nil {
		return nil, frontend.ErrVersionUnavailable
	}
	// A refused session must not stay open: it holds a stream slot, and an
	// Auto part request would otherwise serve it without this check. Prepare
	// ran it on a source it opened, not on a session it found open.
	if ps.Resolution == nil {
		s.playback().Stop(ps.ID)
		return nil, frontend.ErrVersionUnavailable
	}
	if err := check(ctx, ps.Resolution.Release, ps.Info); err != nil {
		s.playback().Stop(ps.ID)
		return nil, err
	}
	playID = ps.ID
	return ps, nil
}

type releaseChoicePreparing struct{ err error }

func (e *releaseChoicePreparing) Error() string               { return e.err.Error() }
func (e *releaseChoicePreparing) Unwrap() error               { return e.err }
func (e *releaseChoicePreparing) PlaybackPendingCode() string { return "version_preparing" }

var _ error = (*releaseChoicePreparing)(nil)

func releaseChoiceReadyLabel(pr *Request) string {
	locale := ""
	if pr != nil {
		locale = pr.RowLocale
		if locale == "" {
			locale = pr.Language
		}
	}
	return quality.ReadyVersionLabel(locale)
}
