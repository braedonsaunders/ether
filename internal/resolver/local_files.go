package resolver

import (
	"context"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

const localFilePreferred = "local file preferred"

func isNativeLocalFile(r core.Release) bool {
	return strings.HasPrefix(r.GUID, "local-file:")
}

// stripNativeLocalFiles removes native local-file: releases from shared
// search batches and cache entries when the indexer supports viewer-scoped
// NativeLocalFileReleases, so detached/shared searches cannot leak
// restricted local files across viewers.
func (s *Service) stripNativeLocalFiles(in []core.Release) []core.Release {
	if s == nil || s.indexer == nil {
		return in
	}
	if _, ok := s.indexer.(core.NativeLocalFileIndexer); !ok {
		return in
	}
	if !slices.ContainsFunc(in, isNativeLocalFile) {
		return in
	}
	out := make([]core.Release, 0, len(in))
	for _, r := range in {
		if !isNativeLocalFile(r) {
			out = append(out, r)
		}
	}
	return out
}

// MayHaveLocalFile reports without running plugin searches or filesystem I/O
// whether req.Title may have a reachable local file.
func (s *Service) MayHaveLocalFile(ctx context.Context, req core.ResolveRequest) bool {
	if req.Title == nil || s.indexer == nil {
		return false
	}
	if req.User != nil {
		ctx = core.WithCatalogViewer(ctx, req.User)
	}
	return s.mayHaveLocalFileFor(ctx, s.searchRequest(ctx, req.Title))
}

func (s *Service) mayHaveLocalFileFor(ctx context.Context, search core.SearchRequest) bool {
	if s.indexer == nil {
		return false
	}
	if presence, ok := s.indexer.(core.LocalFilePresence); ok {
		return presence.MayHaveLocalFile(ctx, search)
	}
	_, hasFolders := s.indexer.(core.LocalFileIndexer)
	_, hasNativeFiles := s.indexer.(core.NativeLocalFileIndexer)
	return hasFolders || hasNativeFiles
}

// WithNativeLocalFilePage builds the same search identities used by
// nativeLocalFilesFor, including cached alternate episode numbering.
func (s *Service) WithNativeLocalFilePage(ctx context.Context, titles []core.Title, load func(context.Context, []core.SearchRequest) context.Context) context.Context {
	var requests []core.SearchRequest
	for i := range titles {
		key := titles[i].Key
		if key.Kind() == core.KindMovie || key.Kind() == core.KindEpisode {
			requests = append(requests, s.cachedSearchRequest(&titles[i]))
		}
	}
	return load(ctx, requests)
}

// nativeLocalFilesFor reads viewer-scoped native local-file releases from the
// database without running indexers or filesystem I/O, and records them in the
// title release lookup table for subsequent explicit play/choice lookups.
func (s *Service) nativeLocalFilesFor(ctx context.Context, req core.ResolveRequest) []core.Release {
	if req.Title == nil || s.indexer == nil {
		return nil
	}
	if req.User != nil {
		ctx = core.WithCatalogViewer(ctx, req.User)
	}
	sreq := s.cachedSearchRequest(req.Title)
	// The native lookup already scopes and validates its matches. The broader
	// presence check also reads folder plugin grants, which cannot supply a
	// native release and would repeat for every title on a shelf.
	rels := s.localFilesFor(ctx, sreq)
	if len(rels) == 0 {
		return nil
	}
	s.rememberReleases(req.Title, rels)
	return rels
}

// menuLocalFiles replaces remembered or pinned native releases with the
// currently authorized versions of those same files, plus any new ones.
func (s *Service) menuLocalFiles(ctx context.Context, req core.ResolveRequest, results []core.Release) []core.Release {
	results = s.stripNativeLocalFiles(results)
	for _, r := range s.nativeLocalFilesFor(ctx, req) {
		results = withRelease(results, r)
	}
	return results
}

func (s *Service) filterCachedLocalVariants(ctx context.Context, req core.ResolveRequest, versions []core.ReleaseVariant) []core.ReleaseVariant {
	if _, ok := s.indexer.(core.NativeLocalFileIndexer); !ok {
		return versions
	}
	if !slices.ContainsFunc(versions, func(v core.ReleaseVariant) bool { return isNativeLocalFile(v.Release) }) {
		return versions
	}
	allowed := s.nativeLocalFilesFor(ctx, req)
	return slices.DeleteFunc(versions, func(v core.ReleaseVariant) bool {
		return isNativeLocalFile(v.Release) && !slices.ContainsFunc(allowed, func(r core.Release) bool {
			return r.GUID == v.Release.GUID
		})
	})
}

// localFirstPreparation includes the request paths that prepare an Auto
// source for later delivery, even when their indexer searches are cache-only.
func localFirstPreparation(ctx context.Context) bool {
	return playbackSearch(ctx) || core.PrerollPreparation(ctx) || core.IsPlaybackProbe(ctx) ||
		core.IsPlaybackDelivery(ctx) || core.IndexerPurpose(ctx) == core.IndexerPurposeWarmup
}

// resolveLocalFileFirst checks local sources before Auto can reuse a fetched
// release or return early from discovery. Admission honors the caller deadline and allows
// foreground playback time to wake a sleeping disk.
func (s *Service) resolveLocalFileFirst(ctx context.Context, req core.ResolveRequest, search core.SearchRequest, profile core.QualityProfile, arr []core.Release, trace *Trace) (*core.Resolution, bool, []string) {
	budget := core.LocalFileProbeTimeout(ctx)
	if !playbackSearch(ctx) && !core.PrerollPreparation(ctx) && !core.IsPlaybackDelivery(ctx) {
		budget = min(budget, core.BackgroundFileProbeTimeout)
	}
	localCtx, cancel := core.WithLocalStartupTimeout(ctx, budget, nil)
	defer cancel()

	files := s.knownLocalFiles(search, arr)
	var failed []string
	// Do not wait on plugin discovery when a check of a mapped file or
	// a known folder result already found a usable source.
	if res, tried := s.admitLocalFiles(localCtx, req, search, profile, files, trace); res != nil {
		return res, true, tried
	} else {
		failed = append(failed, tried...)
	}
	if ctx.Err() != nil || localCtx.Err() != nil {
		return nil, true, failed
	}
	if folders, ok := s.indexer.(core.LocalFileIndexer); ok && (!core.CachedIndexerSearch(ctx) || playbackSearch(ctx) || core.PrerollPreparation(ctx)) {
		releases, complete := folders.LocalFileReleases(localCtx, search)
		if res, tried := s.admitLocalFiles(localCtx, req, search, profile, releases, trace); res != nil {
			return res, true, append(failed, tried...)
		} else {
			failed = append(failed, tried...)
		}
		if localCtx.Err() != nil {
			return nil, true, failed
		}
		return nil, complete, failed
	}
	return nil, true, failed
}

// knownLocalFiles adds to native the files in mapped folders that an earlier search found.
func (s *Service) knownLocalFiles(search core.SearchRequest, native []core.Release) []core.Release {
	files := slices.Clone(native)
	cached, _ := s.peekSearchCacheFor(search)
	for _, r := range expandReleaseFallbacks(cached) {
		if r.GrantedLocalFile() {
			if strings.HasPrefix(r.GUID, "local-file:") {
				continue // native local files come fresh from localFilesFor (viewer-scoped)
			}
			files = withRelease(files, r)
		}
	}
	return files
}

// localFileAhead is the file in a library or a mapped folder that Auto plays before
// it looks at any other copy, from what is known and without opening it. gone reports
// that held is a library file that is no longer there for this viewer.
func (s *Service) localFileAhead(ctx context.Context, req core.ResolveRequest, search core.SearchRequest, profile core.QualityProfile, held core.Release) (ahead core.Release, gone bool) {
	native := s.localFilesFor(ctx, search)
	gone = held.OwnLocalFile() && !slices.ContainsFunc(native, func(r core.Release) bool { return r.GUID == held.GUID })
	return s.firstLocalFile(ctx, req, search, profile, s.knownLocalFiles(search, native)), gone
}

func (s *Service) firstLocalFile(ctx context.Context, req core.ResolveRequest, search core.SearchRequest, profile core.QualityProfile, files []core.Release) core.Release {
	for _, c := range s.rankLocalFiles(ctx, req, search, profile, files, &Trace{}) {
		if c.autoVideo != autoVideoEncode {
			return c.rel
		}
	}
	return core.Release{}
}

// newStartFile is the library file with which Auto starts a title anew, for a page
// that names it. As on Play it comes before a version picked by hand earlier, and the
// limits for copies on the net do not count. known is what the page has found.
func (s *Service) newStartFile(ctx context.Context, req core.ResolveRequest, profile core.QualityProfile, known []core.Release) core.Release {
	if req.ResumePlayback || req.Client.Download || !slices.ContainsFunc(known, core.Release.GrantedLocalFile) {
		return core.Release{}
	}
	req.Prefer, req.PlayedRelease, req.PlayedSelector, req.PlayedReleaseRecord = "", "", "", nil
	if pin, _ := s.pinForResolve(ctx, req); pin != nil {
		return core.Release{}
	}
	req.Client = s.playbackRankingCaps(req.Client)
	return s.firstLocalFile(core.WithLocalResponse(ctx), s.withClientDeliveryBudget(req), s.cachedSearchRequest(req.Title), profile, slices.Clone(known))
}

// OwnFileSince is what became of the copy played last since then: gone reports that it
// was a library file that is no longer there for this viewer. For a copy from the net,
// file is the owner's own file that Auto takes now. It opens nothing.
func (s *Service) OwnFileSince(ctx context.Context, req core.ResolveRequest, played core.Release) (file core.Release, gone bool) {
	if req.Title == nil || s.indexer == nil {
		return core.Release{}, false
	}
	if req.User != nil {
		ctx = core.WithCatalogViewer(ctx, req.User)
	}
	search := s.cachedSearchRequest(req.Title)
	if played.OwnLocalFile() {
		return core.Release{}, !slices.ContainsFunc(s.localFilesFor(ctx, search), func(r core.Release) bool { return r.GUID == played.GUID })
	}
	files := slices.DeleteFunc(slices.Clone(s.localFilesFor(ctx, search)), func(r core.Release) bool { return !r.OwnLocalFile() })
	if len(files) == 0 {
		return core.Release{}, false
	}
	if pin, _ := s.pinForResolve(ctx, req); pin != nil {
		return core.Release{}, false
	}
	dec := decideProfile(s.qualityCfg(), req.Client, req.User, titleTarget(req.Title, s.membershipFor(ctx, req.Title)))
	req.Client = s.playbackRankingCaps(dec.caps)
	return s.firstLocalFile(core.WithLocalResponse(ctx), s.withClientDeliveryBudget(req), search, dec.profile, files), false
}

// OwnFilesReplace reports that Play no longer opens held, a copy prepared earlier: it
// was a library file that is gone, or Auto takes another file from a library now.
func (s *Service) OwnFilesReplace(ctx context.Context, req core.ResolveRequest, held *core.Resolution) bool {
	if req.Title == nil || held == nil || s.indexer == nil {
		return false
	}
	if req.User != nil {
		ctx = core.WithCatalogViewer(ctx, req.User)
	}
	dec := decideProfile(s.qualityCfg(), req.Client, req.User, titleTarget(req.Title, s.membershipFor(ctx, req.Title)))
	req.Client = s.playbackRankingCaps(dec.caps)
	ahead, gone := s.localFileAhead(core.WithLocalResponse(ctx), s.withClientDeliveryBudget(req), s.cachedSearchRequest(req.Title), dec.profile, held.Release)
	if gone || ahead.ID == "" || !core.IsAutoVersionSelector(held.VersionSelector) || preparedMatchesRelease(held, ahead) {
		return gone
	}
	pin, _ := s.pinForResolve(ctx, req)
	return pin == nil
}

// ResolveOwnFile is the owner's own file for an Auto play, or nil when there is
// none that fits. It asks nobody else.
func (s *Service) ResolveOwnFile(ctx context.Context, req core.ResolveRequest) *core.Resolution {
	if req.Title == nil || !core.IsAutoVersionSelector(req.Prefer) || !s.MayHaveLocalFile(ctx, req) {
		return nil
	}
	if pin, _ := s.pinForResolve(ctx, req); pin != nil {
		return nil
	}
	if req.User != nil {
		ctx = core.WithCatalogViewer(ctx, req.User)
	}
	search := s.searchRequest(ctx, req.Title)
	files := slices.DeleteFunc(slices.Clone(s.localFilesFor(ctx, search)), func(r core.Release) bool { return !r.OwnLocalFile() })
	profile := SelectProfileForTitle(s.qualityCfg(), req.Client, req.User, req.Title, s.membershipFor(ctx, req.Title))
	ctx, cancel := core.WithLocalStartupTimeout(core.WithIndexerPurpose(ctx, core.IndexerPurposePlayback), core.LocalFileProbeTimeout(ctx), nil)
	defer cancel()
	res, _ := s.admitLocalFiles(ctx, req, search, profile, files, &Trace{})
	return res
}

func (s *Service) admitLocalFiles(ctx context.Context, req core.ResolveRequest, search core.SearchRequest, profile core.QualityProfile, files []core.Release, trace *Trace) (*core.Resolution, []string) {
	if len(files) == 0 || ctx.Err() != nil {
		return nil, nil
	}
	ranked := s.rankLocalFiles(ctx, req, search, profile, files, trace)
	var failed []string
	// Keep the rest of the local choices available if opening the first fails.
	for i, c := range ranked {
		if c.autoVideo == autoVideoEncode {
			// Leave the file in the main slate if a video copy can win.
			continue
		}
		winner, payload, err := s.validateCandidates(ctx, ranked[i:i+1], trace, 1)
		if err == nil && winner == 0 {
			s.rememberReleases(req.Title, []core.Release{c.rel})
			return s.acceptResolution(ctx, req.Title.Key, ranked, i, payload, trace), failed
		}
		failed = append(failed, c.rel.ID)
		if ctx.Err() != nil {
			for _, rest := range ranked[i+1:] {
				failed = append(failed, rest.rel.ID)
			}
			break
		}
	}
	return nil, failed
}

// rankLocalFiles is the order in which Auto tries the owner's files. It is the one of
// a Play whoever asks, so that a page names, and prepares, the file that will play.
func (s *Service) rankLocalFiles(ctx context.Context, req core.ResolveRequest, search core.SearchRequest, profile core.QualityProfile, files []core.Release, trace *Trace) []candidate {
	files = slices.DeleteFunc(s.normalizeSearchResults(search, files), func(r core.Release) bool {
		return !r.GrantedLocalFile()
	})
	if len(files) == 0 {
		return nil
	}
	ranked, _, err := s.rankCandidatesLocal(inPlayOrder(ctx), req, search, ownFileProfile(profile), files, trace, "", false)
	if err != nil {
		return nil
	}
	return slices.DeleteFunc(ranked, func(c candidate) bool { return !c.localFirst })
}

// ownFileProfile is the profile without the limits that choose among copies on
// the net: size, score and release rules. They do not shut out a file the owner
// already has. Resolution, language and what the device can play still count.
func ownFileProfile(p core.QualityProfile) core.QualityProfile {
	p.MinSizeMBPerMin, p.MaxSizeMBPerMin, p.MinCustomFormatScore, p.ReleaseRules = 0, 0, nil, nil
	return p
}
