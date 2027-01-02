package debrid

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

type playCacheOnlyKey struct{}
type atomicPlayCacheKey struct{}

// WithPlayCacheOnly limits the torrent side of a Play race to existing
// items and providers that can serve cached content without a trial download.
func WithPlayCacheOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, playCacheOnlyKey{}, true)
}

// PlayCacheOnly reports whether an acquisition can race an opening NZB.
func PlayCacheOnly(ctx context.Context) bool {
	return ctx.Value(playCacheOnlyKey{}) != nil
}

// ErrPlayCacheDeferred means regular acquisition may still serve this torrent.
var ErrPlayCacheDeferred = errors.New("torrent acquisition deferred while Usenet is checking")

type quickTorrentDescriptorKey struct{}

const quickTorrentDescriptorBudget = 600 * time.Millisecond

// ErrTorrentDescriptorDeferred leaves an unresolved descriptor eligible for
// the ordinary validation budget if the quick automatic Play pass finds no source.
var ErrTorrentDescriptorDeferred = errors.New("torrent descriptor needs more time")

// WithQuickTorrentDescriptors limits only the indexer descriptor lookup.
// Provider acquisition and media health keep the caller's ordinary budgets.
func WithQuickTorrentDescriptors(ctx context.Context) context.Context {
	return context.WithValue(ctx, quickTorrentDescriptorKey{}, true)
}

func quickTorrentDescriptors(ctx context.Context) bool {
	return ctx.Value(quickTorrentDescriptorKey{}) != nil
}

// reusablePayload uses stable release and episode identities before a tracker
// lookup. Some indexers only return a detail URL; resolving that URL again must
// not hide a complete descriptor already persisted by an earlier play.
func (s *Service) reusablePayload(ctx context.Context, rel core.Release) (Payload, bool) {
	p, ok := s.storedPayload(ctx, payloadKey(rel))
	if !ok || !s.matchesReusablePayload(ctx, p, rel) {
		return Payload{}, false
	}
	e := s.entryByID(p.Provider)
	if e == nil || e.refusesHash(p.InfoHash) {
		return Payload{}, false
	}
	if pace := e.api; pace != nil {
		if pace.answer(ctx, answerKey{hash: p.InfoHash}, pace.now()).verdict == answerBlockedHash ||
			pace.answer(ctx, fileAnswerKey(p.InfoHash, p.Path, p.Size, p.FileID), pace.now()).verdict == answerBlockedFile {
			pace.noteRemembered()
			return Payload{}, false
		}
	}
	if s.checkMediaPaused(p.Provider, p.URL) != nil && !s.isStored(p) {
		return Payload{}, false
	}
	if !s.reusePlayTrial(ctx, p, false) {
		return Payload{}, false
	}
	p.Target = rel.Target
	return p, true
}

func (s *Service) matchesReusablePayload(ctx context.Context, p Payload, rel core.Release) bool {
	// A film stored as a whole needs no link, so an old one does not count against it.
	if p.ReleaseID != rel.ID || ((p.Kind == config.DebridDebridge || PlayCacheOnly(ctx)) && !s.fresh(p) && !s.isStored(p)) {
		return false
	}
	if hash := strings.ToLower(rel.InfoHash); hash != "" && hash != p.InfoHash {
		return false
	}
	return fileIdentityMatches(File{Path: p.Path}, rel.Target) && chosenFileMatchesTarget(p.Path, rel.Target) &&
		(!p.isCompressedZip() || rel.Target != nil && rel.Target.AllowNonVideo)
}

// CachedPlaybackPayload reads a previously issued playback descriptor. A
// provider cache hint alone never starts an acquisition in this path.
func (x *Indexer) CachedPlaybackPayload(ctx context.Context, rel core.Release) []byte {
	if x == nil || x.svc == nil || rel.Protocol != core.ProtocolTorrent {
		return nil
	}
	if p, ok := x.svc.reusablePayload(WithPlayCacheOnly(ctx), rel); ok {
		return p.Encode()
	}
	return nil
}

// fetchTorrent shares descriptor lookup and provider work across concurrent
// detail/Play requests. Work stays on the leading caller's goroutine/context;
// a cancelled leader releases waiters to retry rather than stranding a stream
// or starting an unowned background acquisition.
func (x *Indexer) fetchTorrent(ctx context.Context, rel core.Release) ([]byte, error) {
	if rel.ID == "" {
		return x.fetchTorrentOnce(ctx, rel)
	}
	key := payloadKey(rel) + "\x00" + strings.ToLower(rel.InfoHash) + "\x00" + rel.MagnetURL
	if core.KeepWork(ctx) {
		key += "\x00keep"
	} else if lowPriority(ctx) {
		key += "\x00background"
	}
	if PlayCacheOnly(ctx) {
		key += "\x00play-cache-only"
	}
	if core.IsReleaseHealthCheck(ctx) {
		key += "\x00health"
	}
	if rel.InfoHash == "" && quickTorrentDescriptors(ctx) {
		key += "\x00quick-descriptor"
	}
	if rel.Target != nil {
		target, _ := json.Marshal(rel.Target)
		key += "\x00" + string(target)
	}
	data, err := x.flights.Do(ctx, key, func(ctx context.Context) ([]byte, error) {
		return x.fetchTorrentOnce(ctx, rel)
	})
	if p, decodeErr := DecodePayload(data); decodeErr == nil && !x.svc.reusePlayTrial(ctx, p, false) {
		return nil, ErrGone
	}
	return append([]byte(nil), data...), err
}
