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
	if !ok || p.ReleaseID != rel.ID || (p.Kind == config.DebridDebridge && !s.fresh(p)) {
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
	if s.checkMediaPaused(p.Provider, p.URL) != nil {
		return Payload{}, false
	}
	if hash := strings.ToLower(rel.InfoHash); hash != "" && hash != p.InfoHash {
		return Payload{}, false
	}
	if !fileIdentityMatches(File{Path: p.Path}, rel.Target) || !chosenFileMatchesTarget(p.Path, rel.Target) {
		return Payload{}, false
	}
	if p.isCompressedZip() && (rel.Target == nil || !rel.Target.AllowNonVideo) {
		return Payload{}, false
	}
	if !s.reusePlayTrial(ctx, p, false) {
		return Payload{}, false
	}
	p.Target = rel.Target
	return p, true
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
	if lowPriority(ctx) {
		key += "\x00background"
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
