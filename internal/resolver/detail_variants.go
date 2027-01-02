package resolver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/gob"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/clientreg"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
)

// A detail view may label already configured choices, but must not run release
// ranking, namesake lookups or provider checks on the request goroutine. These
// snapshots are populated only when viewed, use no persistent writes, and share
// the resolver's cancellable background lifetime. Admission still revalidates
// every selected source through the normal resolver.
type detailVariantSnapshot struct {
	variants      []core.ReleaseVariant
	until         time.Time
	pending       bool
	outdated      bool // a refresh arrived while pending: the worker may have read older facts
	searchExpires time.Time
}

// expire makes the next read rebuild the menu, including one that a worker
// is still building. The caller holds bgMu.
func (v *detailVariantSnapshot) expire() {
	v.until = time.Time{}
	v.outdated = v.pending
}

type detailVariantTitleKey struct {
	MoviePublication releasepolicy.MoviePublication
	Bound            string // boundContent
	Key              core.RatingKey
	ShowKey          core.RatingKey
	Runtime          time.Duration
	Language         string
	Countries        []string
	Search           core.SearchRequest
}

type detailVariantUserKey struct {
	ID                int64
	Username          string
	IsOwner           bool
	AllowedLibraries  []core.LibraryID
	AudioLanguages    []string
	PreferOriginal    bool
	SubtitleLanguages []string
}

type detailVariantCacheKey struct {
	Title                   detailVariantTitleKey
	User                    *detailVariantUserKey
	Client                  core.ClientCaps
	PlayedRelease           string
	PlayedSelector          string
	PresentedAudioLanguages []string
	Prefer                  string
	Exclude                 []string
	Limit                   int
	Slots                   bool

	ClientDeliveryBudgetKbps int
	Resume                   bool
	OwnFiles                 uint64 // a file of the title was measured since
	Generation               uint64 // a menu begun before an invalidation is not found after it
}

// detailSettings is the fingerprint of the quality and resolver settings of one
// configuration.
type detailSettings struct {
	revision uint64
	sum      [32]byte
}

// detailSettingsSum encodes those settings once per configuration. Every title
// of a page asks for it.
func (s *Service) detailSettingsSum() ([32]byte, error) {
	s.cfgMu.RLock()
	quality, resolver, revision := s.quality, s.rcfg, s.cfgRevision
	s.cfgMu.RUnlock()
	if kept := s.detailSettings.Load(); kept != nil && kept.revision == revision {
		return kept.sum, nil
	}
	encoded, err := json.Marshal([]any{quality, resolver})
	if err != nil {
		return [32]byte{}, err
	}
	sum := sha256.Sum256(encoded)
	s.detailSettings.Store(&detailSettings{revision, sum})
	return sum, nil
}

func (s *Service) detailVariantKey(req core.ResolveRequest, limit int, slots bool) ([32]byte, error) {
	ck := detailVariantCacheKey{
		ClientDeliveryBudgetKbps: req.ClientDeliveryBudgetKbps,
		Resume:                   req.ResumePlayback,
		OwnFiles:                 s.OwnFilesRevision(req.Title),
		Generation:               s.detailGeneration.Load(),
		Title: detailVariantTitleKey{
			MoviePublication: releasepolicy.MoviePublicationFor(req.Title, s.now()),
			Bound:            s.boundContent(req.Title),
			Key:              req.Title.Key,
			ShowKey:          req.Title.ShowKey,
			Runtime:          req.Title.Runtime,
			Language:         req.Title.Language,
			Countries:        req.Title.Countries,
			Search:           s.titleSearchRequest(req.Title),
		},
		Client:                  req.Client,
		PlayedRelease:           req.PlayedRelease,
		PlayedSelector:          req.PlayedSelector,
		PresentedAudioLanguages: req.PresentedAudioLanguages,
		Prefer:                  req.Prefer,
		Exclude:                 req.Exclude,
		Limit:                   limit,
		Slots:                   slots,
	}
	if req.User != nil {
		var allowed []core.LibraryID
		if !req.User.IsOwner && len(req.User.AllowedLibraries) > 0 {
			allowed = slices.Clone(req.User.AllowedLibraries)
			slices.Sort(allowed)
		}
		ck.User = &detailVariantUserKey{
			ID:                req.User.ID,
			Username:          req.User.Username,
			IsOwner:           req.User.IsOwner,
			AllowedLibraries:  allowed,
			AudioLanguages:    req.User.AudioLanguages,
			PreferOriginal:    req.User.PreferOriginal,
			SubtitleLanguages: req.User.SubtitleLanguages,
		}
	}
	// Gob preserves server-only caps, but walks maps in random order.
	// Put the decoder maps in the deterministic JSON portion of the key.
	decoderMaps := []any{ck.Client.VideoProfiles, ck.Client.VideoLevels, ck.Client.VideoMaxHeights, ck.Client.VideoMaxBitrates}
	ck.Client.VideoProfiles, ck.Client.VideoLevels, ck.Client.VideoMaxHeights, ck.Client.VideoMaxBitrates = nil, nil, nil, nil
	var keyBuf bytes.Buffer
	if err := gob.NewEncoder(&keyBuf).Encode(ck); err != nil {
		return [32]byte{}, err
	}
	if ck.Title.Search.AnimeEpisode() {
		_, generation := s.cachedAnimeEntries(ck.Title.Search)
		// Bind the menu to the entry decisions used by a current Play request.
		if err := json.NewEncoder(&keyBuf).Encode(generation); err != nil {
			return [32]byte{}, err
		}
	}
	videoOff, remoteCap := s.transcodeSettingsFor(req.Client)
	settings, err := s.detailSettingsSum()
	if err != nil {
		return [32]byte{}, err
	}
	encoded, err := json.Marshal([]any{keyBuf.Bytes(), decoderMaps, settings[:], s.playbackAccounts(), videoOff, remoteCap})
	if err != nil {
		return [32]byte{}, err
	}
	return sha256.Sum256(encoded), nil
}

// Playback can hand its strict ranking to the menu when both read the same
// pool and policy. Admission and the relaxed higher-version pool stay separate.
type versionRanking struct {
	results []core.Release
	ranked  []candidate
	until   time.Time
}

func (s *Service) versionRankingKey(req core.ResolveRequest, search core.SearchRequest, profile core.QualityProfile, pinID string) ([32]byte, bool) {
	videoOff, _ := s.transcodeSettingsFor(req.Client)
	if videoOff || req.Client.Protocol != "vela" || req.Client.Download || !core.IsAutoVersionSelector(req.Prefer) ||
		req.PreferredOnly || pinID != "" || len(req.Exclude)+len(req.ExcludeReleases) != 0 {
		return [32]byte{}, false
	}
	req.Prefer, req.PlayedRelease, req.PlayedSelector, req.PresentedAudioLanguages = "", "", "", nil
	detail, err := s.detailVariantKey(req, 0, true)
	if err != nil {
		return [32]byte{}, false
	}
	// Normalize transient request flags. Search results themselves are
	// checked separately, including their targets and metadata.
	search.Fresh = false
	fields := []any{detail, search, search.EffectiveEpisodeOrder(), profile}
	if search.AnimeEpisode() && search.AnimeNames() != nil {
		fields = append(fields, search.AnimeNames().Generation)
	}
	raw, err := json.Marshal(fields)
	return sha256.Sum256(raw), err == nil
}

func (s *Service) readVersionRanking(key [32]byte, results []core.Release) ([]candidate, bool) {
	s.bgMu.Lock()
	rank, ok := s.versionRankings[key]
	s.bgMu.Unlock()
	if !ok || !s.now().Before(rank.until) || !reflect.DeepEqual(rank.results, results) {
		return nil, false
	}
	if slices.ContainsFunc(rank.ranked, func(c candidate) bool { return s.ExecutableRelease(c.rel) }) {
		return nil, false
	}
	return slices.Clone(rank.ranked), true
}

func (s *Service) storeVersionRanking(key [32]byte, results []core.Release, ranked []candidate) {
	now := s.now()
	s.bgMu.Lock()
	defer s.bgMu.Unlock()
	if s.bgClosed {
		return
	}
	if s.versionRankings == nil {
		s.versionRankings = make(map[[32]byte]versionRanking)
	}
	for k, rank := range s.versionRankings {
		if !now.Before(rank.until) {
			delete(s.versionRankings, k)
		}
	}
	if len(s.versionRankings) < 16 {
		s.versionRankings[key] = versionRanking{slices.Clone(results), slices.Clone(ranked), now.Add(15 * time.Second)}
	}
}

func (s *Service) detailVariantTTL(versions []core.ReleaseVariant) time.Duration {
	hasConcrete := false
	for _, v := range versions {
		if v.Release.ID != "" && !strings.HasPrefix(v.Release.ID, core.VersionSelectorPrefix) {
			hasConcrete = true
			break
		}
	}
	if !hasConcrete {
		return 15 * time.Second
	}
	ttl := 5 * time.Minute
	if sttl := s.searchTTL(); sttl > 0 && sttl < ttl {
		ttl = sttl
	}
	if ttl < 15*time.Second {
		ttl = 15 * time.Second
	}
	return ttl
}

// retainDetailAuto keeps the already shown source while search returns
// tentative replacements. A new ranked winner can take over once its
// release is known playable and its streams have been probed.
func (s *Service) retainDetailAuto(req core.ResolveRequest, previous, next []core.ReleaseVariant) []core.ReleaseVariant {
	if len(previous) == 0 || !previous[0].Auto {
		return next
	}
	prior := previous[0]
	if prior.Release.ID == "" || core.IsAutoVersionSelector(prior.Release.ID) ||
		s.VersionSourceUnavailable(req.Title.Key, prior.Release) {
		return next
	}
	if len(next) == 0 {
		return cloneDetailVariants(previous)
	}
	auto := next[0]
	if !auto.Auto || auto.Pinned || auto.Remembered || auto.StartsOnFile {
		return next
	}
	if auto.Release.ID == prior.Release.ID {
		if auto.Info.Estimated && !prior.Info.Estimated && prior.Info.HasPlayableMedia() {
			next[0].Info = core.CloneMediaInfo(prior.Info)
		}
		return next
	}
	if (auto.Availability == core.VersionInstant || auto.Availability == core.VersionCached) &&
		!auto.Info.Estimated && auto.Info.HasPlayableMedia() {
		return next
	}
	prior.Info = core.CloneMediaInfo(prior.Info)
	next[0] = prior
	return next
}

// retainDetailMenu keeps a transiently smaller ranking from taking away
// choices that were already published for this viewer and device.
//
// A positional (Plex) menu keeps no earlier menu or Auto. A Plex app names a
// version by its position and Media id, and a read that computes the menu
// itself (a cold detail read, a restart) must list exactly what a read of
// this snapshot lists. A retained menu was filled from an earlier search and
// ranking, so the two reads would list different files under one id.
func (s *Service) retainDetailMenu(req core.ResolveRequest, previous, next []core.ReleaseVariant) []core.ReleaseVariant {
	if positionalMenu(req) {
		return next
	}
	if len(next) < len(previous) && slices.ContainsFunc(previous, func(v core.ReleaseVariant) bool {
		return v.Release.ID != "" && !strings.HasPrefix(v.Release.ID, core.VersionSelectorPrefix)
	}) {
		// Keep the prior menu only while its concrete sources remain eligible.
		// An empty row stood for a copy that the search could still find. It goes
		// once the new menu lists it no longer.
		available := slices.DeleteFunc(cloneDetailVariants(previous), func(v core.ReleaseVariant) bool {
			if v.Release.ID == v.ID && !v.EditionSlot {
				return !v.Auto && len(next) > 0 && !slices.ContainsFunc(next, func(n core.ReleaseVariant) bool { return n.ID == v.ID })
			}
			return s.VersionSourceUnavailable(req.Title.Key, v.Release)
		})
		if len(available) > len(next) && available[0].Auto {
			mobile := req.Client.Protocol == "plex" && clientreg.AndroidMobile(req.Client)
			if mobile && len(next) > 0 && next[0].Auto && core.IsAutoVersionSelector(available[0].Release.ID) &&
				!core.IsAutoVersionSelector(next[0].Release.ID) {
				available[0] = next[0]
			}
			// A same-quality pick is relative to Auto. Fill retained Plex
			// placeholders only when both menus rank against the same source.
			if req.Client.Protocol == "plex" && len(next) > 0 && next[0].Auto && sameReleaseFile(available[0].Release, next[0].Release) {
				for i, prior := range available {
					if prior.Release.ID != prior.ID {
						continue
					}
					slot, ok := parseVersionSlot(prior.ID)
					if !ok || (!mobile && slot.Kind != "alternative") {
						continue
					}
					if j := slices.IndexFunc(next, func(v core.ReleaseVariant) bool {
						return v.ID == prior.ID && v.Release.ID != "" && v.Release.ID != v.ID
					}); j >= 0 {
						available[i] = next[j]
					}
				}
			}
			return available
		}
	}
	return s.retainDetailAuto(req, previous, next)
}

// detailSearchExpiry stamps a detail snapshot with what it was built from.
// A snapshot is current while the stamp is unchanged. For most menus that is
// the cached search's expiry. A positional (Plex) menu is built from the
// title's release set (positional_menu.go), so its stamp is the set's
// revision and whether the set is known: a probe, a health verdict or the
// search cache expiring does not change its rows, and does not make a read
// rebuild them.
func (s *Service) detailSearchExpiry(ctx context.Context, req core.ResolveRequest) time.Time {
	if positionalMenu(req) && req.Title != nil {
		return s.positionalStamp(ctx, req)
	}
	if entry, ok := s.searchEntry(searchCacheKey(s.titleSearchRequest(req.Title))); ok && entry.completeForVersionSlots(s.sourcesFor(ctx, req)) {
		return entry.expires
	}
	return time.Time{}
}

// cacheDetailVariants stabilizes ranked menus from foreground reads too.
func (s *Service) cacheDetailVariants(req core.ResolveRequest, limit int, slots bool, versions []core.ReleaseVariant) []core.ReleaseVariant {
	if s == nil || req.Title == nil {
		return versions
	}
	key, err := s.detailVariantKey(req, limit, slots)
	if err != nil {
		return versions
	}
	return s.cacheDetailVariantsAt(key, req, versions, s.detailSearchExpiry(context.Background(), req))
}

func (s *Service) cacheDetailVariantsAt(key [32]byte, req core.ResolveRequest, versions []core.ReleaseVariant, searchExpires time.Time) []core.ReleaseVariant {
	s.bgMu.Lock()
	entry := s.detailVariants[key]
	var previous []core.ReleaseVariant
	var until time.Time
	if entry != nil {
		previous, until = entry.variants, entry.until // stored variants are immutable
	}
	s.bgMu.Unlock()
	versions = s.retainDetailMenu(req, previous, versions)
	if len(versions) == 0 {
		return versions
	}
	now := s.now()
	ttl := s.detailVariantTTL(versions)
	s.bgMu.Lock()
	defer s.bgMu.Unlock()
	// A worker still owns its flight. Publish the synchronous result into
	// its entry so other readers can use it while that flight finishes.
	if current := s.detailVariants[key]; current != nil && (current != entry || current.until != until) {
		// A positional menu is a function of its inputs: this result is
		// what the worker computed too, whatever its length.
		if len(current.variants) >= len(versions) && !positionalMenu(req) {
			return cloneDetailVariants(current.variants)
		}
	}
	if s.bgClosed || s.detailVariants[key] != entry || (entry != nil && entry.until != until) {
		return versions
	}
	if s.detailVariants == nil {
		s.detailVariants = make(map[[32]byte]*detailVariantSnapshot)
	}
	if entry == nil && len(s.detailVariants) >= 128 {
		for k, v := range s.detailVariants {
			if !v.pending && !now.Before(v.until) {
				delete(s.detailVariants, k)
			}
		}
		if len(s.detailVariants) >= 128 {
			return versions
		}
	}
	if entry == nil {
		entry = &detailVariantSnapshot{}
		s.detailVariants[key] = entry
	}
	entry.variants = cloneDetailVariants(versions)
	entry.until = now.Add(ttl)
	entry.searchExpires = searchExpires
	return versions
}

// CachedVersionSlotSources returns the concrete sources behind lightweight
// list slots, using the same cached ranking as the listed menu.
func (s *Service) CachedVersionSlotSources(ctx context.Context, req core.ResolveRequest, limit int) []core.ReleaseVariant {
	req = s.withClientDeliveryBudget(req)
	return s.filterCachedLocalVariants(ctx, req, s.cachedSlotMenu(ctx, req, limit))
}

// cachedSlotMenu reuses a ranked menu on cheap list reads without running
// ranking or scheduling one worker per listed title.
func (s *Service) cachedSlotMenu(ctx context.Context, req core.ResolveRequest, limit int) []core.ReleaseVariant {
	if req.Title == nil {
		return nil
	}
	s.bgMu.Lock()
	cached := len(s.detailVariants) != 0
	s.bgMu.Unlock()
	if !cached {
		return nil
	}
	key, err := s.detailVariantKey(req, limit, true)
	if err != nil {
		return nil
	}
	now := s.now()
	searchExpires := s.detailSearchExpiry(ctx, req)
	s.bgMu.Lock()
	defer s.bgMu.Unlock()
	if entry := s.detailVariants[key]; entry != nil && (now.Before(entry.until) || positionalMenu(req)) && entry.searchExpires.Equal(searchExpires) {
		// A positional snapshot lists the rows of its stamp's release set
		// whatever its age; only its labels and readiness age.
		return cloneDetailVariants(entry.variants)
	}
	return nil
}

// detailVariantRead hands out the stored menu and starts a refresh when it has
// aged. current says whether these very rows were built from searchExpires'
// inputs, fresh or not: the refresh may store a newer menu before the caller
// looks again.
func (s *Service) detailVariantRead(requestCtx context.Context, req core.ResolveRequest, limit int, key [32]byte, searchExpires time.Time) (rows []core.ReleaseVariant, fresh, current bool, err error) {
	now := s.now()
	s.bgMu.Lock()
	entry := s.detailVariants[key]
	if entry != nil && now.Before(entry.until) && entry.searchExpires.Equal(searchExpires) {
		result := cloneDetailVariants(entry.variants)
		s.bgMu.Unlock()
		return result, true, true, nil
	}
	var stale []core.ReleaseVariant
	if entry != nil && len(entry.variants) > 0 {
		stale = cloneDetailVariants(entry.variants)
		current = entry.searchExpires.Equal(searchExpires)
	}
	if s.bgClosed || (entry != nil && entry.pending) || s.detailVariantWorkers >= 2 {
		s.bgMu.Unlock()
		return stale, false, current, nil
	}
	// Gob retains runtime-only identity facts (including alternative titles)
	// that JSON intentionally omits. Serialize once to own the request's slices
	// before starting a worker.
	var request bytes.Buffer
	if err := gob.NewEncoder(&request).Encode(req); err != nil {
		s.bgMu.Unlock()
		return stale, false, current, err
	}
	if s.detailVariants == nil {
		s.detailVariants = make(map[[32]byte]*detailVariantSnapshot)
	}
	if entry == nil && len(s.detailVariants) >= 128 {
		for k, v := range s.detailVariants {
			if !v.pending && !now.Before(v.until) {
				delete(s.detailVariants, k)
			}
		}
		if len(s.detailVariants) >= 128 {
			s.bgMu.Unlock()
			return stale, false, current, nil
		}
	}
	if entry == nil {
		entry = &detailVariantSnapshot{pending: true}
		s.detailVariants[key] = entry
	} else {
		entry.pending = true
	}
	s.detailVariantWorkers++
	s.bgWG.Add(1)
	s.bgMu.Unlock()
	var owned core.ResolveRequest
	if err := gob.NewDecoder(bytes.NewReader(request.Bytes())).Decode(&owned); err != nil {
		s.bgMu.Lock()
		entry.pending = false
		if len(entry.variants) == 0 && s.detailVariants[key] == entry {
			delete(s.detailVariants, key)
		}
		s.detailVariantWorkers--
		s.bgMu.Unlock()
		s.bgWG.Done()
		return stale, false, current, err
	}
	// Only the caller that started this refresh owns its completion.
	// The menu still builds under the resolver's lifetime after a disconnect.
	finish := perftrace.BeginBackgroundWork(requestCtx)
	vaultPage, hasVaultPage := requestCtx.Value(vaultVersionPageKey{}).(vaultVersionPage)
	go func() {
		defer s.bgWG.Done()
		defer finish()
		ctx, cancel := context.WithTimeout(s.bgCtx, 5*time.Second)
		defer cancel()
		if hasVaultPage {
			ctx = context.WithValue(ctx, vaultVersionPageKey{}, vaultPage)
		}
		versions, err := s.versionSlots(ctx, owned, limit, true)
		s.bgMu.Lock()
		previous, until := entry.variants, entry.until
		s.bgMu.Unlock()
		versions = s.retainDetailMenu(owned, previous, versions)
		ttl := s.detailVariantTTL(versions)
		currentExpiry := s.detailSearchExpiry(context.Background(), owned)
		s.bgMu.Lock()
		entry.pending = false
		s.detailVariantWorkers--
		// The request may have published a fresher result during this flight.
		if err == nil && searchExpires.Equal(currentExpiry) && entry.until == until {
			entry.variants = cloneDetailVariants(versions)
			entry.until = s.now().Add(ttl)
			entry.searchExpires = searchExpires
		} else if len(entry.variants) == 0 && s.detailVariants[key] == entry {
			delete(s.detailVariants, key)
		}
		if entry.outdated {
			entry.expire()
		}
		s.bgMu.Unlock()
	}()
	return stale, false, current, nil
}

// positionalStamp is detailSearchExpiry for a positional menu.
func (s *Service) positionalStamp(ctx context.Context, req core.ResolveRequest) time.Time {
	// Ordinary detail and playback keep the existing independent stamp read.
	// A prepared page supplies the same revision without a scalar read.
	if _, prepared := ctx.Value(releaseSetPageKey{}).(*releaseSetPage); !prepared {
		ctx = context.Background()
	}
	_, revision, known := s.releaseSetFor(ctx, req.Title.Key)
	if !known {
		entry, ok := s.searchEntry(searchCacheKey(s.titleSearchRequest(req.Title)))
		known = ok && entry.completeForVersionSlots(s.sourcesFor(ctx, req))
	}
	// The stamp names the set's revision, whether it is known and the
	// invalidations so far (detailGeneration): the inputs a positional
	// list is built from that change without a search.
	var b [17]byte
	binary.LittleEndian.PutUint64(b[:8], revision)
	binary.LittleEndian.PutUint64(b[8:16], s.detailGeneration.Load())
	if known {
		b[16] = 1
	}
	sum := sha256.Sum256(b[:])
	return time.Unix(0, int64(binary.LittleEndian.Uint64(sum[:8])>>1))
}

func cloneDetailVariants(in []core.ReleaseVariant) []core.ReleaseVariant {
	if in == nil {
		return nil
	}
	out := append([]core.ReleaseVariant(nil), in...)
	for i := range out {
		out[i].Info = core.CloneMediaInfo(in[i].Info)
		// Release records are immutable cache entries; only presentation media
		// facts are modified by callers when overlaying a persisted probe.
	}
	return out
}

// RefreshDetailVariants marks detail-variant snapshots stale so the
// next read keeps concrete releases immediately (allowing callers to overlay
// freshly stored probes) while scheduling a background refresh.
func (s *Service) RefreshDetailVariants() {
	if s == nil {
		return
	}
	s.bgMu.Lock()
	clear(s.versionRankings)
	for _, v := range s.detailVariants {
		v.expire()
	}
	s.bgMu.Unlock()
}

// InvalidateDetailVariants drops completed cached detail-variant snapshots so
// policy, pin, viewer-choice, or search-cache updates appear on the next read.
func (s *Service) InvalidateDetailVariants() {
	if s == nil {
		return
	}
	s.descriptorPools.reset()
	s.detailGeneration.Add(1)
	s.bgMu.Lock()
	clear(s.versionRankings)
	for k, v := range s.detailVariants {
		if v.pending {
			v.expire()
		} else {
			delete(s.detailVariants, k)
		}
	}
	s.bgMu.Unlock()
}

// SourceGeneration changes when a local scan or source change invalidates
// the available versions, even when no search has ranked the new files yet.
func (s *Service) SourceGeneration() uint64 { return s.detailGeneration.Load() }
