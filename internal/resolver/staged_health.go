package resolver

import (
	"cmp"
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Staged health (config.Usenet.StagedHealth, off by default): a pre-play
// Usenet check answers after its first stage and checks the rest of the same
// sample in the background (core.StagedHealth). Every article an unstaged
// check verifies is still verified; only the point Play may start moves.
// A background stage that finds a missing article records exactly what a
// failed check records (verdict cache, failed-health and failed-grab marks,
// release-health report), and playback, which waits for the background
// verdict by release ID (core.StagedHealthWaiter), fails over.

// Quick re-checks: a release whose 6 h trust expired after a passed check
// gets a smaller first stage when that pass is recent enough. Older posts
// that passed are steadier (takedowns come early in a post's life), so they
// keep the quick re-check for longer. The background stage always checks the
// whole remaining sample.
const (
	quickRecheckWindow       = 24 * time.Hour
	quickRecheckSettledAge   = 7 * 24 * time.Hour
	quickRecheckSettledWin   = 3 * 24 * time.Hour
	quickRecheckVeteranAge   = 30 * 24 * time.Hour
	quickRecheckVeteranWin   = 7 * 24 * time.Hour
	stagedHealthBookkeeping  = 30 * time.Second
	maxQuickRecheckRetention = quickRecheckVeteranWin
)

func (s *Service) stagedHealthOn() bool {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	return s.stagedHealth
}

// stagedHealthFor reports whether a pre-play check of rel may be staged:
// the owner turned it on, the release is Usenet and not pinned, and the
// check is for a Play whose session can replace the release
// (core.AllowStagedHealth).
func (s *Service) stagedHealthFor(ctx context.Context, rel core.Release, pinned bool) bool {
	return !pinned && protocolOf(rel) == core.ProtocolUsenet && playbackSearch(ctx) &&
		core.StagedHealthAllowed(ctx) && s.stagedHealthOn()
}

// quickRecheckWindowFor is how long after a passed check a re-check of rel
// may stage a quick first stage, by the post's age.
func quickRecheckWindowFor(rel core.Release, now time.Time) time.Duration {
	posted := cmp.Or(rel.UsenetDate, rel.PubDate)
	if posted.IsZero() || posted.After(now) {
		return quickRecheckWindow
	}
	switch age := now.Sub(posted); {
	case age >= quickRecheckVeteranAge:
		return quickRecheckVeteranWin
	case age >= quickRecheckSettledAge:
		return quickRecheckSettledWin
	}
	return quickRecheckWindow
}

// verifiedRetention is how long passed checks are kept: the trust window,
// or long enough to find the last pass of a quick re-check when staged
// health is on.
func (s *Service) verifiedRetention() time.Duration {
	if s.healthTTL > 0 && s.stagedHealthOn() {
		return max(s.healthTTL, maxQuickRecheckRetention)
	}
	return s.healthTTL
}

// lastVerifiedAt returns when key last passed a check, however long ago
// (as far as the table keeps it).
func (s *Service) lastVerifiedAt(ctx context.Context, key string) (time.Time, bool) {
	if key == "" || s.healthTTL <= 0 {
		return time.Time{}, false
	}
	s.mu.RLock()
	at, ok := s.verified[key]
	s.mu.RUnlock()
	if ok || s.db == nil {
		return at, ok
	}
	var unix int64
	if err := s.db.QueryRowContext(ctx, `SELECT checked_at FROM resolver_verified WHERE release_id=? AND sample_version=1`, key).Scan(&unix); err != nil {
		return time.Time{}, false
	}
	return time.Unix(unix, 0), true
}

// quickRecheck reports whether a check of rel (not recently verified) is a
// re-check of a release that passed within its quick re-check window.
func (s *Service) quickRecheck(ctx context.Context, rel core.Release, keys []string) bool {
	now := s.now()
	window := quickRecheckWindowFor(rel, now)
	for _, k := range keys {
		if at, ok := s.lastVerifiedAt(ctx, k); ok && !at.After(now) && now.Sub(at) < window {
			return true
		}
	}
	return false
}

// stagedCheck is what the background verdict of one staged check needs to
// record a damaged release.
type stagedCheck struct {
	s          *Service
	ctx        context.Context // values of the check, without its deadline
	rel        core.Release
	nzb        []byte
	verifyKeys []string
	extraKeys  []string
	healthKeys []string
	evidence   *core.ReleaseEvidence // the first stage's provider facts
	request    *core.StagedHealth
}

// newStagedCheck prepares a staged check of rel. The returned request goes
// on the check's context (core.WithStagedHealth).
func (s *Service) newStagedCheck(ctx context.Context, rel core.Release, nzb []byte, verifyKeys, extraKeys, healthKeys []string, evidence *core.ReleaseEvidence) *stagedCheck {
	c := &stagedCheck{
		s: s, ctx: context.WithoutCancel(ctx), rel: rel, nzb: nzb,
		verifyKeys: verifyKeys, extraKeys: extraKeys, healthKeys: healthKeys, evidence: evidence,
	}
	c.request = &core.StagedHealth{Quick: s.quickRecheck(ctx, rel, verifyKeys), Done: c.done}
	return c
}

// started reports whether the check answered after its first stage, so
// the passed check's release-health report waits for the background stage.
func (c *stagedCheck) started() bool { return c != nil && c.request.Started() }

func (c *stagedCheck) done(r core.StagedHealthResult) {
	s := c.s
	// A failed check made during Play's speculative candidate checks is
	// recorded once its result is used; a background verdict has no later
	// caller, so it is recorded here, outside the speculative marker.
	ctx := context.WithValue(c.ctx, speculativeHealthKey{}, nil)
	ctx, cancel := context.WithTimeout(ctx, stagedHealthBookkeeping)
	defer cancel()
	stop := context.AfterFunc(s.bgCtx, cancel)
	defer stop()
	switch {
	case r.Err == nil:
		if c.evidence != nil && s.releaseHealth != nil {
			s.releaseHealth.Observe(ctx, c.rel, c.healthKeys, c.nzb, c.evidence, nil, true, false, true)
		}
	case r.Damaged():
		s.unverify(ctx, c.verifyKeys)
		s.recordUsenetVerdict(c.rel, c.nzb, false, r.Err.Error())
		s.recordFailedValidation(ctx, c.rel, validation{rel: c.rel, healthChecked: true, err: r.Err, extraContentKeys: c.extraKeys})
		if c.evidence != nil && s.releaseHealth != nil {
			evidence := r.Evidence
			if evidence == nil {
				evidence = c.evidence
			}
			s.releaseHealth.Observe(ctx, c.rel, c.healthKeys, c.nzb, evidence, r.Err, false, false, true)
		}
	default:
		// Inconclusive (network, shutdown): nothing is proved missing, but
		// the whole sample did not pass either, so the next Play checks
		// again instead of trusting the first stage for 6 h.
		s.unverify(ctx, c.verifyKeys)
	}
}

// unverify drops passed-check marks without the invalidation a failed
// release triggers (forgetVerified): the release is not known to be bad.
func (s *Service) unverify(ctx context.Context, keys []string) {
	if len(keys) == 0 {
		return
	}
	s.mu.Lock()
	for _, k := range keys {
		delete(s.verified, k)
	}
	s.mu.Unlock()
	if s.db == nil {
		return
	}
	// Queued like markVerified's write, so it cannot run before it.
	s.persistBookkeeping(ctx, func(ctx context.Context) {
		for _, k := range keys {
			if k != "" {
				_, _ = s.db.ExecContext(ctx, `DELETE FROM resolver_verified WHERE release_id=?`, k)
			}
		}
	})
}
