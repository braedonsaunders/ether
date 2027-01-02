package resolver

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
	"github.com/braedonsaunders/ether/internal/vault"
)

// Playback uses the same local account snapshot as indexer search. An
// indexer with no account layer takes care of its own releases.
func (s *Service) playbackAccounts() debrid.PlaybackAccounts {
	if idx, ok := s.indexer.(interface {
		PlaybackAccounts() debrid.PlaybackAccounts
	}); ok {
		return idx.PlaybackAccounts()
	}
	return debrid.PlaybackAccounts{Debrid: true, Usenet: true}
}

// PlaybackAccountAvailable also covers a resume or a prepared source that
// playback can reopen without running the resolver.
func (s *Service) PlaybackAccountAvailable(rel core.Release) bool {
	return s.playbackAccounts().Allows(rel.Protocol)
}

// ReasonSourceNotAllowed is why a listing is left out that the profile, or Keep,
// may not use.
const ReasonSourceNotAllowed = "its source is left out by the settings for where releases may come from"

// sourceSettings is what the configuration says of who may serve.
type sourceSettings struct {
	keep       *core.ReleaseSources
	onlyChosen map[string]bool // the ids of the indexers that serve only where they are named
	limited    bool            // some profile in use leaves a source out
	household  *core.SourcePolicy
	feeds      *core.SourcePolicy
	keeping    map[string]*core.SourcePolicy // by the profile's name
	playing    *sync.Map                     // by the profile's selection key, *core.SourcePolicy
}

func readSourceSettings(cfg config.Config) sourceSettings {
	out := sourceSettings{keep: cfg.Keep.Sources(), onlyChosen: map[string]bool{}, keeping: map[string]*core.SourcePolicy{}, playing: &sync.Map{}}
	for _, ix := range cfg.Indexers {
		if ix.OnlyWhereChosen {
			out.onlyChosen[ix.Source().ID] = true
		}
	}
	var play []*core.SourcePolicy
	for _, p := range profilesInUse(cfg.Quality) {
		play = append(play, releasepolicy.Sources(p))
	}
	out.household = core.OneOfSourcePolicies(play...)
	out.feeds = out.household
	// A kept title can have any profile, also one that plays nothing.
	feeds := slices.Clone(play)
	for _, p := range cfg.Quality.Profiles {
		out.limited = out.limited || releasepolicy.Sources(p) != nil
		out.keeping[p.Name] = releasepolicy.Sources(p, out.keep)
		feeds = append(feeds, out.keeping[p.Name])
	}
	if cfg.Keep.Enabled {
		out.feeds = core.OneOfSourcePolicies(feeds...)
	}
	return out
}

// profilesInUse are the profiles that the defaults and the rules can choose.
func profilesInUse(q config.Quality) []core.QualityProfile {
	out := []core.QualityProfile{fallbackProfile(q, false).profile, fallbackProfile(q, true).profile}
	for _, r := range q.Rules {
		if p, ok := core.FindProfile(q.Profiles, r.Profile); ok && r.Profile != "" {
			out = append(out, p)
		}
	}
	return out
}

func (s *Service) sourceCfg() sourceSettings {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	return s.sourcing
}

// playSources is who may serve what is played with profile p.
func (s *Service) playSources(p core.QualityProfile) *core.SourcePolicy {
	return s.sourceCfg().play(p)
}

func (c sourceSettings) play(p core.QualityProfile) *core.SourcePolicy {
	if p.SelectionKey == "" || c.playing == nil {
		return releasepolicy.Sources(p) // a draft
	}
	if policy, ok := c.playing.Load(p.SelectionKey); ok {
		return policy.(*core.SourcePolicy)
	}
	policy := releasepolicy.Sources(p)
	c.playing.Store(p.SelectionKey, policy)
	return policy
}

// ProfileSources is that of the stored profile name.
func (s *Service) ProfileSources(name string) *core.SourcePolicy {
	p, _ := core.FindProfile(s.qualityCfg().Profiles, name)
	return s.playSources(p)
}

// keepSources is who may serve the copies that Keep takes under the stored profile p.
func (s *Service) keepSources(p core.QualityProfile) *core.SourcePolicy {
	return s.sourceCfg().keepFor(p)
}

func (c sourceSettings) keepFor(p core.QualityProfile) *core.SourcePolicy {
	if policy, ok := c.keeping[p.Name]; ok {
		return policy
	}
	return releasepolicy.Sources(p, c.keep)
}

// keepSourcesNow gives who may serve one search for titles with some stored profiles, by
// the settings as they are now: what becomes of them during the search does not change
// whom it may ask. A name that is no profile adds nobody.
func (s *Service) keepSourcesNow() func(profiles ...string) *core.SourcePolicy {
	stored, c := s.qualityCfg().Profiles, s.sourceCfg()
	return func(profiles ...string) *core.SourcePolicy {
		var each []*core.SourcePolicy
		for _, name := range profiles {
			if p, ok := core.FindProfile(stored, name); ok {
				each = append(each, c.keepFor(p))
			}
		}
		if len(each) == 0 {
			return core.NewSourcePolicy(func(core.IndexerSource) bool { return true }, "nobody")
		}
		return core.OneOfSourcePolicies(each...)
	}
}

// sourcesFor is who may serve req, by the profile it plays with.
func (s *Service) sourcesFor(ctx context.Context, req core.ResolveRequest) *core.SourcePolicy {
	if !s.sourceCfg().limited {
		return nil
	}
	return s.playSources(s.ProfileForTitle(ctx, req.Client, req.User, req.Title))
}

// householdSources is who may serve a search made for whoever opens the title: all
// that some profile in use may use.
func (s *Service) householdSources() *core.SourcePolicy { return s.sourceCfg().household }

// FeedSources is who may serve anybody here, Keep included. A feed of another
// indexer is not read.
func (s *Service) FeedSources() *core.SourcePolicy { return s.sourceCfg().feeds }

// EvidenceSources is who may serve the background's search for whether t is out: the
// home's profile judges what it finds (feedClient).
func (s *Service) EvidenceSources(ctx context.Context, t *core.Title) *core.SourcePolicy {
	return s.sourcesFor(ctx, core.ResolveRequest{Title: t, Client: feedClient})
}

// sourceRule is who may serve one ranking, read from the settings once.
type sourceRule struct {
	policy     *core.SourcePolicy
	onlyChosen map[string]bool
	keep       bool
}

// sourceRule is that of what is played with profile p, or of what Keep takes under it.
func (s *Service) sourceRule(p core.QualityProfile, keep bool) sourceRule {
	c := s.sourceCfg()
	if keep {
		return sourceRule{c.keepFor(p), c.onlyChosen, true}
	}
	return sourceRule{c.play(p), c.onlyChosen, false}
}

// limits reports whether the rule can leave anything out.
func (r sourceRule) limits() bool { return r.policy != nil || len(r.onlyChosen) > 0 }

// takes reports whether rel, a listing of an indexer, may serve. What is there already
// is no listing: a file of the owner's, and what the library has, of which only the
// kind counts, and only for Keep.
func (r sourceRule) takes(rel core.Release) bool {
	switch {
	case !r.limits() || rel.GrantedLocalFile() || rel.IndexerID == "" || rel.Protocol == core.ProtocolUnstated:
		return true
	case rel.IndexerID == vault.IndexerID:
		return !r.keep || r.policy.Takes(rel.Protocol)
	}
	return r.policy.MayServe(core.IndexerSource{ID: rel.IndexerID, Name: rel.Indexer, Protocol: rel.Protocol, OnlyChosen: r.onlyChosen[rel.IndexerID]})
}

// sourceRejection is why rel, listed as listedID, cannot serve req, or "". The release
// asked for and the one the viewer saved for the title are choices of their own, as a
// pin is, which is not asked about here.
func (env rankEnv) sourceRejection(req core.ResolveRequest, rel core.Release, listedID string) string {
	chosen := func(id string) bool { return id != "" && (id == rel.ID || id == listedID) }
	if env.anySource || env.sources.takes(rel) || chosen(req.Prefer) || env.savedChoice != nil && chosen(env.savedChoice()) {
		return ""
	}
	return ReasonSourceNotAllowed
}

// sourceLister is implemented by indexers that know who can be asked.
type sourceLister interface {
	Serves(*core.SourcePolicy) (anyone, torrents bool)
}

// nobodyServes reports whether the settings leave nobody to ask under p.
func (s *Service) nobodyServes(p *core.SourcePolicy) bool {
	l, ok := s.indexer.(sourceLister)
	if !ok || p == nil && len(s.sourceCfg().onlyChosen) == 0 {
		return false
	}
	anyone, _ := l.Serves(p)
	return !anyone
}

// keepServes reports whether the settings leave Keep anybody to ask for a title with the
// stored profile, and anybody who can have torrents. known is false if no profile has that
// name.
func (s *Service) keepServes(profile string) (anyone, torrents, known bool) {
	p, known := core.FindProfile(s.qualityCfg().Profiles, profile)
	if l, lists := s.indexer.(sourceLister); lists && known {
		anyone, torrents = l.Serves(s.keepSources(p))
		return anyone, torrents, true
	}
	return true, true, known
}

// KeepNobodyServes reports whether the settings leave Keep nobody to ask for a title
// with the stored profile.
func (s *Service) KeepNobodyServes(profile string) bool {
	anyone, torrents, _ := s.keepServes(profile)
	return !torrents && !(anyone && s.keepsNZBs())
}

// KeepSeasonSources reports whether the settings leave the stored profile a source that
// Keep can search a season at: one that can have torrents, for a season gets nothing else.
// known is false if no profile has that name.
func (s *Service) KeepSeasonSources(profile string) (has, known bool) {
	_, has, known = s.keepServes(profile)
	return has, known
}

// KeepTakesNZBs reports whether the settings leave the stored profile an indexer whose NZBs
// Keep can save. For a name that is no profile it says yes, as it is not known.
func (s *Service) KeepTakesNZBs(profile string) bool {
	p, known := core.FindProfile(s.qualityCfg().Profiles, profile)
	l, lists := s.indexer.(sourceLister)
	if !known || !lists {
		return true
	}
	anyone, _ := l.Serves(releasepolicy.Sources(p, s.sourceCfg().keep, &core.ReleaseSources{From: core.SourcesUsenet}))
	return anyone && s.keepsNZBs()
}

// limitsEverybody reports whether p leaves out only what every profile in use does,
// so that what a search under it did not find is not to be had here.
func (s *Service) limitsEverybody(p *core.SourcePolicy) bool {
	return p.Key() == s.householdSources().Key()
}

// setUnavailableFor remembers that a whole search under p found nothing that plays. For
// the title it counts where p is everybody's. Otherwise it counts under p alone, and in
// memory, as the search's own answer is.
func (s *Service) setUnavailableFor(ctx context.Context, key int64, p *core.SourcePolicy, ttl time.Duration) {
	switch {
	case s.nobodyServes(p):
		return // that says nothing about the title
	case s.limitsEverybody(p):
		s.setAvailability(ctx, key, false, ttl)
		return
	case halfTheSources(ctx):
		return
	}
	policy, now := s.availabilityProfileKey(ctx, core.RatingKey(key)), s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.limitedAvail == nil {
		s.limitedAvail = map[int64]map[string]availEntry{}
	}
	each := s.limitedAvail[key]
	if each == nil {
		boundMap(s.limitedAvail, maxAvailEntries, func(each map[string]availEntry) bool {
			for _, e := range each {
				if !now.After(e.expires) {
					return false
				}
			}
			return true
		})
		each = map[string]availEntry{}
		s.limitedAvail[key] = each
	}
	each[p.Key()] = availEntry{policy: policy, checked: now, expires: now.Add(ttl)}
}

// limitedVerdict is what setUnavailableFor remembers under p alone, also when it has
// expired (lastUnavailableChecked), until something plays for the title.
func (s *Service) limitedVerdict(ctx context.Context, key int64, p *core.SourcePolicy) (availEntry, bool) {
	s.mu.RLock()
	e, ok := s.limitedAvail[key][p.Key()]
	s.mu.RUnlock()
	if !ok || e.policy != s.availabilityProfileKey(ctx, core.RatingKey(key)) {
		return availEntry{}, false
	}
	if all, known := s.getAvailability(ctx, key); known && all.available && all.checked.After(e.checked) {
		return availEntry{}, false
	}
	return e, true
}

// availabilityFor is getAvailability for a search under p.
func (s *Service) availabilityFor(ctx context.Context, key int64, p *core.SourcePolicy) (availEntry, bool) {
	if e, ok := s.limitedVerdict(ctx, key, p); ok && !s.now().After(e.expires) {
		return e, true
	}
	return s.getAvailability(ctx, key)
}

// lastUnavailableFor is lastUnavailableChecked for a search under p.
func (s *Service) lastUnavailableFor(ctx context.Context, key int64, p *core.SourcePolicy) (time.Time, bool) {
	if e, ok := s.limitedVerdict(ctx, key, p); ok {
		return e.checked, true
	}
	return s.lastUnavailableChecked(ctx, key)
}

// knownUnavailable reports whether anybody here remembers the title as not available.
func (s *Service) knownUnavailable(ctx context.Context, key core.RatingKey) bool {
	s.mu.RLock()
	limited := len(s.limitedAvail[int64(key)]) > 0
	s.mu.RUnlock()
	if limited {
		return true
	}
	e, known := s.getAvailability(ctx, int64(key))
	return known && !e.available
}

// onlyListedSources reports whether rows were all left out for their source.
func onlyListedSources(candidates []CandidateTrace) bool {
	return len(candidates) > 0 && !slices.ContainsFunc(candidates, func(c CandidateTrace) bool { return c.Reason != ReasonSourceNotAllowed })
}
