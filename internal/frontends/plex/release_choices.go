package plex

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/quality"
	"github.com/go-chi/chi/v5"
	"golang.org/x/text/language"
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
	choices, err := source.ReleaseChoices(frontend.WithLocalResponse(ctx), req, false)
	if err != nil {
		return versions
	}
	out := mergePlexReleaseChoices(versions, choices, pr, t.Type == frontend.TypeEpisode)
	if pr.detailRefillRequested && !slices.ContainsFunc(choices, playableReleaseChoice) {
		s.watchVariants(pr, t)
	}
	return out
}

// Auto and the configured choices keep their selectors. An exact listing
// for a file already offered by an explicit slot adds no new source.
func mergePlexReleaseChoices(versions, choices []frontend.ReleaseVariant, pr *Request, episode bool) []frontend.ReleaseVariant {
	out := append([]frontend.ReleaseVariant(nil), versions...)
	var packChoices map[string]bool
	files := map[string]int{}
	for i, v := range out {
		if !v.Auto && v.Release.ID != "" && !placeholderSlot(v) &&
			v.ID != frontend.MoreVersionsSelector &&
			frontend.VersionSlotLanguage(v.ID) == "" {
			for _, key := range plexReleaseFileKeys(v.Release) {
				files[key] = i
			}
		}
	}
	for _, v := range choices {
		if !playableReleaseChoice(v) {
			continue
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
		v.Label += " · " + releaseChoiceStatus(pr, releaseChoiceCached(v))
		keys := plexReleaseFileKeys(v.Release)
		i := len(out)
		for _, key := range keys {
			if at, ok := files[key]; ok {
				i = min(i, at)
			}
		}
		if i == len(out) {
			out = append(out, v)
		} else if plexVersionReadiness(v.Availability) > plexVersionReadiness(out[i].Availability) {
			if isReleaseChoice(out[i].ID) {
				out[i] = v
			} else {
				// Keep a configured selector and any probe for this file.
				if out[i].ID == out[i].Release.ID {
					out[i].ID = v.Release.ID
				}
				if out[i].Info.Estimated {
					out[i].Info = v.Info
				}
				out[i].Release = v.Release
				out[i].Availability, out[i].AvailabilityNote = v.Availability, v.AvailabilityNote
			}
		}
		for _, key := range keys {
			files[key] = i
		}
	}
	return out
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
	t, err := s.choiceTitle(ctx, pr, key)
	if err != nil {
		return nil, err
	}
	ps, err := s.openReleaseChoice(ctx, pr, t, caps, selector)
	if err == nil || !allowFallback || !strings.HasPrefix(selector, releaseChoicePrefix) || ctx.Err() != nil {
		return ps, err
	}
	if !versionSourceUnavailable(err) && !errors.Is(err, frontend.ErrNoSources) && !errors.Is(err, frontend.ErrSourceUnavailable) {
		return nil, err
	}
	s.log.Info("plex: listed release unavailable, playing auto version", "key", key, "selector", selector, "err", err)
	// Keep the chosen Media and Part IDs. Auto can consume the tap's
	// prepared source and the admission binds those IDs to that release.
	if !frontend.IsPlaybackProbe(ctx) {
		ctx = frontend.WithExplicitPlay(ctx)
	}
	return s.prepareForRelease(ctx, pr.User, key, caps, "", false)
}

func (s *Server) openReleaseChoice(ctx context.Context, pr *Request, t *frontend.Title, caps frontend.ClientCaps, selector string) (*frontend.PlaySession, error) {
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
			release, ok = source.LookupReleaseChoice(ctx, key, id)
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
	// Payload fetches, archive validation and provider queues can all
	// outlast the app's wait. Keep preparing the exact release for a retry.
	ps, err := s.plexSources().Prepare(ctx, pr.User, key, caps, release.ID, true, releaseChoiceWait)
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
	// Auto part request would otherwise serve it without this check.
	if ps.Resolution == nil || ps.Resolution.Release.ID != release.ID {
		s.playback().Stop(ps.ID)
		return nil, frontend.ErrVersionUnavailable
	}
	if err := source.CheckReleaseChoice(ctx, req, ps.Resolution.Release, ps.Info); err != nil {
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

var releaseChoiceLocales = language.NewMatcher([]language.Tag{
	language.English, language.Czech, language.Danish, language.German,
	language.Spanish, language.Finnish, language.French, language.Italian,
	language.Japanese, language.Korean, language.Make("nb"), language.Dutch,
	language.Polish, language.BrazilianPortuguese, language.Russian, language.Swedish,
	language.Turkish, language.Ukrainian, language.SimplifiedChinese, language.TraditionalChinese,
})

func releaseChoiceStatus(pr *Request, cached bool) string {
	labels := [...][2]string{
		{"Ready to play", "Needs download"}, {"Připraveno k přehrání", "Je nutné stáhnout"},
		{"Klar til afspilning", "Skal downloades"}, {"Abspielbereit", "Download nötig"},
		{"Listo para reproducir", "Requiere descarga"}, {"Valmis toistoon", "Vaatii latauksen"},
		{"Prêt à lire", "Téléchargement nécessaire"}, {"Pronto da riprodurre", "Richiede il download"},
		{"再生できます", "ダウンロードが必要"}, {"재생 가능", "다운로드 필요"},
		{"Klar til avspilling", "Må lastes ned"}, {"Klaar om af te spelen", "Download vereist"},
		{"Gotowe do odtworzenia", "Wymaga pobrania"}, {"Pronto para reproduzir", "Precisa baixar"},
		{"Готово к просмотру", "Нужно скачать"}, {"Klar att spela upp", "Behöver laddas ned"},
		{"Oynatmaya hazır", "İndirme gerekli"}, {"Готово до перегляду", "Потрібно завантажити"},
		{"可立即播放", "需要下载"}, {"可立即播放", "需要下載"},
	}
	_, index := language.MatchStrings(releaseChoiceLocales, pr.Language)
	if cached {
		return labels[index][0]
	}
	return labels[index][1]
}
