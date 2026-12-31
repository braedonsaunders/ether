package playback

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sort"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	previewSmooth     = 30 * time.Second
	previewAfterStall = 2 * time.Minute
	previewLead       = 5 * time.Second
)

// PreviewFetchReason is empty while this play can spare a request and the
// other plays using the same service are well. Check again during a fill.
// Neither the speed measurements nor the cache learn of these checks.
func (m *Manager) PreviewFetchReason(input string) string {
	g := m.generationFor(input)
	if g == nil {
		return "source"
	}
	return m.previewFetchReason(g)
}

// previewReader is what a play is judged by. Local files have no fetches, but
// the rest of the rules is the same.
type previewReader interface {
	core.PreviewServiceReporter
	Size() int64
	PreviewReserve(from, end int64) bool
}

// previewService names what a play shares with others. All local files count as
// one, because nothing says which of them are on the same disk.
func (g *generation) previewService() string {
	film := g.from()
	if _, local := film.(core.LocalFileSource); local || g.ownFile() {
		return ownPreviewService
	}
	if src, ok := film.(core.PreviewServiceReporter); ok {
		return src.PreviewService()
	}
	return ""
}

func (m *Manager) previewFetchReason(g *generation) string {
	var src previewReader
	film := g.from()
	if _, local := film.(core.LocalFileSource); local {
		src = ownFile{m, g, g.src.Size()}
	} else if remote, ok := film.(core.PreviewSource); ok && !g.ownFile() {
		src = remote
	} else {
		return "source"
	}
	service := src.PreviewService()
	if service == "" {
		return "source"
	}
	m.mu.Lock()
	opening := m.closed || m.draining || m.pendingN > 0 || m.pendingVersionSwitches > 0 || m.standbyActive > 0
	plays := slices.Collect(maps.Values(m.sessions))
	m.mu.Unlock()
	if opening {
		return "opening"
	}
	now := m.now()
	for _, s := range plays {
		if s == g.sess {
			continue
		}
		other := s.current()
		if other == nil {
			continue
		}
		if other.previewService() == service && m.previewPlay(other, nil, now) != "" {
			return "another play"
		}
	}
	return m.previewPlay(g, src, now)
}

// src is nil for a fellow play. Only the requesting play must prove
// its own throughput and reserve.
func (m *Manager) previewPlay(g *generation, src previewReader, now time.Time) string {
	s := g.sess
	s.mu.Lock()
	if s.cur != g {
		s.mu.Unlock()
		return "source"
	}
	at, pos, kind := s.viewerAt, s.viewerPosition, s.decision
	stale := !at.IsZero() && (now.Before(at) || now.Sub(at) > viewerReportGap)
	inactive := !s.readAheadHolderLocked() || s.viewerState == "paused" || s.viewerState == "stopped" || s.redirect.delivered() || s.caps.Download
	// Until the first report, protect startup. An old report must
	// not leave stale slow checks blocking this service.
	if inactive || stale || src != nil && (at.IsZero() || s.viewerState != "playing" || s.mediaBytes.Load() == 0) {
		s.mu.Unlock()
		if src == nil {
			return ""
		}
		return "inactive"
	}
	var reason string
	switch {
	case !at.IsZero() && (s.viewerState == "buffering" || s.exp.stalled || !s.exp.bufferingSince.IsZero() || now.Sub(s.previewStall) < previewAfterStall):
		reason = "stall"
	case s.decisionPending.Load() || s.failingOver.Load() || s.directBitrateRestart.Load() || s.requiresRemux || s.inputFailureReason != "" || now.Before(s.directFillUntil):
		reason = "busy"
	case now.Sub(s.directRead.since) < previewSmooth,
		src != nil && s.previewSince.IsZero(), !at.IsZero() && at.Sub(s.previewSince) < previewSmooth:
		reason = "settling"
	}
	s.mu.Unlock()
	if reason != "" {
		return reason
	}
	g.mu.Lock()
	gone, busy := g.retired, g.retryPending
	info := g.info // the index is replaced as a whole
	g.mu.Unlock()
	if gone || g.ctx != nil && g.ctx.Err() != nil {
		return "source"
	}
	if read := g.reads.oldest(now); busy || g.deadRead.Load() != nil || g.backgroundFailover.Load() || read != nil && now.Sub(read.start) >= 2*time.Second {
		return "busy"
	}
	s.speedMu.Lock()
	rates := s.delivery.previewRates
	switch {
	case now.Sub(s.genSince) < previewSmooth || now.Sub(s.speedSeekAt) < previewSmooth || now.Before(s.graceUntil):
		reason = "settling"
	case s.encoderSlowChecks > 0 || s.slowChecks > 0 || s.deliverySlowChecks.slowChecks > 0 || !s.slowBlockedSince.IsZero() || !s.deliverySlowChecks.slowBlockedSince.IsZero():
		reason = "busy"
	}
	s.speedMu.Unlock()
	if reason != "" || at.IsZero() {
		return reason
	}
	var output core.HLSSession
	if m.deps.HLSLookup != nil {
		if h, ok := m.deps.HLSLookup(s.id); ok {
			output = h
		}
	}
	pos += now.Sub(at)
	var b core.RecoveryBuffer
	switch h := output.(type) {
	case interface {
		PreviewBuffer(time.Duration) core.RecoveryBuffer
	}:
		b = h.PreviewBuffer(pos)
	case core.RecoveryBufferSource:
		b = h.RecoveryBuffer()
	}
	if now.Sub(b.SeekAt) < previewSmooth || !at.After(b.SeekAt) {
		return "settling"
	}
	if src == nil {
		return ""
	}
	film := fileBps(info, src.Size())
	for _, rate := range rates {
		if rate > 0 && rate < 1.25*film {
			return "speed"
		}
	}
	if output != nil || kind != core.DecisionDirectPlay {
		if b.Position > pos || b.ReadyUntil-pos < previewLead {
			return "reserve"
		}
	} else if !previewDirectReserve(src, info, pos) {
		return "reserve"
	}
	return ""
}

// Require the entire stretch between the keyframes enclosing the lead.
// Interpolation inside a long gap cannot prove the viewer's next bytes.
func previewDirectReserve(src previewReader, info core.MediaInfo, pos time.Duration) bool {
	if pos < 0 || info.Duration-pos < previewLead {
		return false
	}
	if info.FormatStartTime != nil {
		pos += *info.FormatStartTime
	}
	pts := info.Keyframes
	i := sort.Search(len(pts), func(i int) bool { return pts[i].Time > pos }) - 1
	j := sort.Search(len(pts), func(i int) bool { return pts[i].Time >= pos+previewLead })
	if i < 0 || j <= i || j >= len(pts) {
		return false
	}
	return src.PreviewReserve(pts[i].Offset, pts[j].Offset)
}

// PreviewPlaying reports whether this viewer still has a current play.
func (m *Manager) PreviewPlaying(input string) bool {
	g := m.generationFor(input)
	if g == nil {
		return false
	}
	now := m.now()
	s := g.sess
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cur == g && s.readAheadHolderLocked() && s.viewerState == "playing" && now.Sub(s.viewerAt) <= viewerReportGap
}

// FetchPreview asks for one missing run. The worker checks again whether
// the whole frame is here before giving it to the decoder.
func (m *Manager) FetchPreview(ctx context.Context, input string, at time.Duration) (int, error) {
	g := m.generationFor(input)
	if g == nil || !g.acquire() {
		return 0, core.ErrNotAvailable
	}
	defer g.release()
	src, ok := g.from().(previewFiller)
	if !ok {
		return 0, core.ErrNotAvailable
	}
	index := g.previewIndex()
	off, length, ok := g.heldSpan(index, at)
	if !ok {
		return 0, errors.ErrUnsupported
	}
	if here, _ := g.heldPreviewHead(src, index); !here {
		return 0, core.ErrNotAvailable
	}
	return m.fillPreview(ctx, input, g, src, at, off, length)
}

type previewFiller interface {
	core.PreviewSource
	core.HeldReaderAt
}

// fillPreview asks for one missing run of what the frame at at needs, if this
// play can spare a request and has some allowance left.
func (m *Manager) fillPreview(ctx context.Context, input string, g *generation, src previewFiller, at time.Duration, off, length int64) (int, error) {
	// PreviewBudget checks PreviewFetchReason now and for each request.
	budget, err := m.PreviewBudget(ctx, input, at)
	if err != nil {
		return 0, err
	}
	job, cancel := context.WithCancel(budget)
	defer cancel()
	if g.ctx != nil {
		defer context.AfterFunc(g.ctx, cancel)()
	}
	s := g.sess
	s.mu.Lock()
	if s.cur != g || s.closed || s.viewerState != "playing" || s.previewCancel != nil {
		s.mu.Unlock()
		return 0, core.ErrNotAvailable
	}
	s.previewCancel = cancel
	s.mu.Unlock()
	cost, err := src.FillPreview(job, off, length)
	s.mu.Lock()
	s.previewCancel = nil
	s.previewCost.Requests += cost.Requests
	s.previewCost.Asked += cost.Asked
	s.previewCost.Received += cost.Received
	closed := s.closed
	s.mu.Unlock()
	if closed {
		m.logPreviewCost(s)
	}
	if err == nil && cost.Requests == 0 && src.HeldFrom(off, length) < length {
		// A play is loading the missing pieces. Spend no try.
		err = core.PreviewLoading(m.now())
	}
	m.log.Debug("seek preview fetch", "session", s.id, "slot", at, "bytes", cost.Received, "requests", cost.Requests, "err", err)
	return cost.Requests, err
}

// If a request is still ending, let it report the final totals. Stopping
// a play never waits for a preview.
func (m *Manager) logPreviewCost(s *session) {
	s.mu.Lock()
	if s.previewCancel != nil || s.previewCost.Requests == 0 {
		s.mu.Unlock()
		return
	}
	cost := s.previewCost
	s.previewCost = core.PreviewCost{}
	s.mu.Unlock()
	m.log.Info("seek previews for playback", "session", s.id, "requests", cost.Requests, "asked", cost.Asked, "bytes", cost.Received)
}
