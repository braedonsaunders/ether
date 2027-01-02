package livetv

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// ServeContinuous writes a live session as one continuous MPEG-TS response,
// starting at the live edge, for IPTV apps that request a ".ts" stream rather
// than an HLS playlist. Each segment is the same one HLS clients receive, so
// sharing, policy and source failover are unchanged. It reports false, having
// written nothing, when the session's media is not MPEG-TS (fMP4 timelines);
// the caller then serves the HLS playlist instead.
func (s *Service) ServeContinuous(w http.ResponseWriter, r *http.Request, id string, u *core.User) bool {
	ss, err := s.getSession(r.Context(), id, u)
	if err != nil {
		writeStreamError(w, err)
		return true
	}
	ss.mu.Lock()
	shared := ss.broadcast != nil
	lease := ss.owned
	ss.mu.Unlock()
	if shared {
		s.serveBroadcastContinuous(w, r, ss)
		return true
	}
	if lease == nil || lease.tl == nil {
		writeStreamError(w, core.ErrNotFound)
		return true
	}
	tl := lease.tl
	if err := tl.waitStarted(r.Context()); err != nil {
		writeStreamError(w, err)
		return true
	}
	if !tl.tsOnly() {
		return false
	}
	tl.mu.Lock()
	seq := tl.nextSeq - 1
	if n := len(tl.window); n > 0 {
		seq = tl.window[n-1].seq
	}
	tl.mu.Unlock()
	if seq < 0 {
		seq = 0
	}
	core.SetMediaPaced(w, true)
	w.Header().Set("Content-Type", "video/mp2t")
	w.Header().Set("Cache-Control", "no-store")
	observed := s.observeContinuousMedia(w, ss)
	observed.inParts = true
	releaseOnDisconnect := false
	defer func() {
		if releaseOnDisconnect {
			s.leave(ss)
		}
	}()
	defer observed.done()
	if r.Method == http.MethodHead {
		observed.WriteHeader(http.StatusOK)
		return true
	}
	if !s.back(r.Context(), ss) {
		writeStreamError(observed, core.ErrNotFound)
		return true
	}
	observed.WriteHeader(http.StatusOK)
	defer context.AfterFunc(ss.ctx, observed.stopWriting)()
	defer func() {
		heard := s.clockNow()
		ss.heard.Store(&heard)
		if ss.activeReads.Add(-1) == 0 && (r.Context().Err() != nil || observed.writeFailed) {
			releaseOnDisconnect = true
		}
	}()
	allowed, stop := s.followRules(r.Context(), ss, u, true)
	defer stop()
	for {
		seg, _, err := tl.segment(allowed, seq)
		if errors.Is(err, core.ErrNotFound) && allowed.Err() == nil && !ss.isClosed() {
			// The producer is between segments or restarting; keep the edge.
			tl.mu.Lock()
			behind := seq < tl.nextSeq-int64(len(tl.window))
			if behind && len(tl.window) > 0 {
				seq = tl.window[0].seq
			}
			closed := tl.closed
			tl.mu.Unlock()
			if closed {
				return true
			}
			continue
		}
		if err != nil || seg.ext != "ts" || allowed.Err() != nil {
			return true
		}
		s.touchMedia(ss)
		if _, err := observed.Write(seg.data); err != nil {
			return true
		}
		if flush, ok := w.(http.Flusher); ok {
			flush.Flush()
		}
		seq = seg.seq + 1
	}
}

func (s *Service) serveBroadcastContinuous(w http.ResponseWriter, r *http.Request, ss *session) {
	index, err := s.broadcastSegments(r.Context(), ss)
	if err != nil {
		writeStreamError(w, err)
		return
	}
	after := beforeLatest(index)
	core.SetMediaPaced(w, true)
	w.Header().Set("Content-Type", "video/mp2t")
	w.Header().Set("Cache-Control", "no-store")
	observed := s.observeContinuousMedia(w, ss)
	observed.inParts = true
	releaseOnDisconnect := false
	defer func() {
		if releaseOnDisconnect {
			s.leave(ss)
		}
	}()
	defer observed.done()
	if r.Method == http.MethodHead {
		observed.WriteHeader(http.StatusOK)
		return
	}
	if !s.back(r.Context(), ss) {
		writeStreamError(observed, core.ErrNotFound)
		return
	}
	observed.WriteHeader(http.StatusOK)
	defer context.AfterFunc(ss.ctx, observed.stopWriting)()
	defer func() {
		heard := s.clockNow()
		ss.heard.Store(&heard)
		if ss.activeReads.Add(-1) == 0 && (r.Context().Err() != nil || observed.writeFailed) {
			releaseOnDisconnect = true
		}
	}()
	for {
		seg, err := index.Wait(r.Context(), after)
		if err != nil && r.Context().Err() == nil {
			// Its converter has ended, or the app fell behind. The answer goes on.
			if index = s.nextOutput(r.Context(), ss, index, err); index != nil {
				after = beforeLatest(index)
				continue
			}
			return
		}
		if err != nil || !s.broadcastSegmentAllowed(r.Context(), ss, seg) || ss.isClosed() {
			return
		}
		s.touchMedia(ss)
		part := r.Clone(r.Context())
		part.Header = r.Header.Clone()
		part.Header.Del("Range")
		part.Method = http.MethodGet
		index.ServeTS(&broadcastTSWriter{ResponseWriter: observed, header: make(http.Header)}, part, seg.Seq)
		if observed.writeFailed {
			return
		}
		if flush, ok := w.(http.Flusher); ok {
			flush.Flush()
		}
		after = seg.Seq
	}
}

// beforeLatest is the piece before the newest one of an output.
func beforeLatest(index transcode.SegmentIndex) int64 {
	if latest, ok := index.Latest(); ok {
		return latest.Seq - 1
	}
	return -1
}

// outputWait is how long an answer waits for its converter to be started again.
const outputWait = 30 * time.Second

// nextOutput is what a long answer goes on with after why ended its output: the one that
// takes its place, or the same one when the app only fell behind. nil ends the answer.
func (s *Service) nextOutput(ctx context.Context, ss *session, old transcode.SegmentIndex, why error) transcode.SegmentIndex {
	ctx, cancel := context.WithTimeout(ctx, outputWait)
	defer cancel()
	for ctx.Err() == nil && !ss.isClosed() {
		index, err := s.broadcastSegments(ctx, ss)
		if err == nil && (index != old || errors.Is(why, core.ErrNotFound)) {
			return index
		}
		sleepCtx(ctx, 250*time.Millisecond)
	}
	return nil
}

func (ss *session) isClosed() bool {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	return ss.closed || ss.ctx.Err() != nil
}
