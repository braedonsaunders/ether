package livetv

import (
	"context"
	"sync"

	"github.com/braedonsaunders/ether/internal/transcode"
)

type broadcastQueuedFrame struct {
	tick       int64
	frame      transcode.RawFrame
	charge     int64
	guaranteed bool // holds one of the queue's guaranteed picture slots
}

const broadcastPictureHandoff = 2

// broadcastGuaranteedPictures is how many pictures beyond the free handoff a
// rendition's queue may hold without asking the shared lookahead budget: an
// encoder still taking the previous ticks' pictures never costs a picture.
const broadcastGuaranteedPictures = broadcastPictureHandoff

// Encoder scheduling must not stop the output clock or discard PCM. Beyond
// a second of backlog, thin pictures while preserving every audio tick.
// An element cut always carries its new picture on the exact tick.
// An encoder reporting below realtime enters pressure at a quarter second,
// before a fresh viewer's short opening window can run dry.
// Beyond the queue window, extra backlog retains PCM and cut pictures only.
type broadcastFrameQueue struct {
	mu         sync.Mutex
	frames     []broadcastQueuedFrame
	head       int
	fps        int
	tick       int64
	taken      int64                              // the last tick the encoder took
	pieceAt    func(tick int64) (at, every int64) // see continuousEncoder.PieceAt
	repeating  bool
	repeats    int // pictures repeated so far
	held       transcode.RawFrame
	closed     bool
	heldPolicy []any
	ready      chan struct{}
	// tolerance is the backlog (in ticks) the output's published lead can
	// absorb before pictures degrade; below fps it is ignored.
	tolerance int
	// guaranteed picture slots beyond the free handoff, charged to the
	// lookahead budget for the queue's life so no decoded-input queue can
	// take them; guaranteedUsed of them hold queued pictures.
	guaranteed, guaranteedUsed int
	releaseGuarantee           func()
	room                       *transcode.RawBacklog // for a second of pictures more
}

func newBroadcastFrameQueue(fps int) *broadcastFrameQueue {
	return &broadcastFrameQueue{fps: fps, taken: -1, frames: make([]broadcastQueuedFrame, 0, fps*6), ready: make(chan struct{}, 1)}
}

// guarantee charges slots pictures of pictureBytes to the lookahead budget
// for the queue's life, and keeps room for a second of them. A published tick
// that finds its encoders still taking earlier pictures queues there instead
// of competing with decoded-input lookahead. Call it before the first push.
func (q *broadcastFrameQueue) guarantee(slots int, pictureBytes int64) {
	if slots <= 0 || pictureBytes <= 0 {
		return
	}
	release := transcode.GuaranteeRawLookahead(int64(slots) * pictureBytes)
	q.mu.Lock()
	if q.closed || q.releaseGuarantee != nil {
		q.mu.Unlock()
		release()
		return
	}
	q.guaranteed, q.releaseGuarantee = slots, release
	q.room = transcode.NewRawBacklog(int64(q.fps) * pictureBytes)
	q.mu.Unlock()
}

func (q *broadcastFrameQueue) push(frame transcode.RawFrame, forcePicture, slowEncoder bool) (changed, repeating bool, pending int) {
	return q.pushReserved(frame, forcePicture, slowEncoder, 0, false)
}

// pushReserved takes ownership of a startup picture reservation, if present.
// A startup burst tick leaves the last guaranteed slot free: the burst pays
// for its own lookahead, so the first steady tick after it always has room.
func (q *broadcastFrameQueue) pushReserved(frame transcode.RawFrame, forcePicture, slowEncoder bool, charge int64, bursting bool) (changed, repeating bool, pending int) {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		q.room.Release(charge)
		return false, false, 0
	}
	frame = frame.RetainVideo()
	pending = len(q.frames) - q.head
	guaranteed := false
	was := q.repeating
	threshold, recovery := max(q.fps, q.tolerance), q.fps/4
	limit := max(queueWaits*q.fps, q.tolerance+q.fps*6)
	if !bursting && pending >= limit {
		if left := q.leaveOutLocked(); left > 0 {
			frame.LeftOut, pending = left, len(q.frames)-q.head
		}
	}
	if slowEncoder {
		threshold, recovery = max(1, q.fps/4), max(1, q.fps/8)
	}
	if pending >= threshold {
		q.repeating = true
	} else if pending <= recovery {
		q.repeating = false
	}
	// Preserve the output clock, exact cut pictures and every audio tick.
	// Beyond the small handoff allowance, request room for each new picture.
	// Past six seconds, keep occasional motion while the shared picture
	// budget allows. Retain the usual cadence for shorter dips.
	stride := int64(3)
	if pending >= 6*q.fps {
		stride = 9
	}
	repeat := q.repeating && (q.tick%stride != 0 || pending >= q.fps*queueWaits)
	samePicture := len(frame.Video) > 0 && len(frame.Video) == len(q.held.Video) && &frame.Video[0] == &q.held.Video[0]
	if pending < broadcastPictureHandoff || forcePicture || repeat || samePicture {
		q.room.Release(charge)
		charge = 0
	} else if charge == 0 && q.held.Video != nil {
		slots := q.guaranteed
		if bursting {
			slots--
		}
		if q.guaranteedUsed < slots {
			q.guaranteedUsed++
			guaranteed = true
		} else if size := int64(len(frame.Video)); q.room.Try(size) {
			charge = size
		} else {
			repeat = true
			q.repeating = true
		}
	}
	if repeat && !forcePicture && q.held.Video != nil {
		frame.SetVideoFrom(q.held)
		frame.RepeatVideo = true
		q.repeats++
		frame.PolicyTags = mergeBroadcastTags(frame.PolicyTags, q.heldPolicy)
	} else {
		q.held.SetVideoFrom(frame)
		q.heldPolicy = frame.PolicyTags
	}
	q.tick++
	q.frames = append(q.frames, broadcastQueuedFrame{tick: q.tick - 1, frame: frame, charge: charge, guaranteed: guaranteed})
	changed, repeating = was != q.repeating, q.repeating
	q.mu.Unlock()
	select {
	case q.ready <- struct{}{}:
	default:
	}
	return
}

func (q *broadcastFrameQueue) pop(ctx context.Context) (transcode.RawFrame, bool) {
	for {
		if ctx.Err() != nil {
			return transcode.RawFrame{}, false
		}
		q.mu.Lock()
		if q.head < len(q.frames) {
			frame := q.frames[q.head]
			q.taken = frame.tick
			q.frames[q.head] = broadcastQueuedFrame{}
			q.room.Release(frame.charge)
			if frame.guaranteed {
				q.guaranteedUsed--
			}
			q.head++
			if q.head == len(q.frames) {
				q.frames = q.frames[:0]
				q.head = 0
			} else if q.head >= q.fps*6 {
				n := copy(q.frames, q.frames[q.head:])
				clear(q.frames[n:])
				q.frames = q.frames[:n]
				q.head = 0
			}
			q.mu.Unlock()
			return frame.frame, true
		}
		q.mu.Unlock()
		select {
		case <-ctx.Done():
			return transcode.RawFrame{}, false
		case <-q.ready:
		}
	}
}

// queueWaits is how many seconds may wait for an encoder that does not keep up. Up to
// there a player plays on from what it has. Beyond that it stands, and all that waits is
// one picture again and again: it is left out with its sound, and the channel goes on with
// what is on now. The same holds for the next time: each time costs the player a break and
// the server a new encoder, so they must not come close together.
const queueWaits = 12

// leaveOutLocked takes whole segments out of what waits, up to the tick that comes next,
// if a segment begins with that. It returns how many ticks are left out before it.
func (q *broadcastFrameQueue) leaveOutLocked() int64 {
	if q.pieceAt == nil {
		return 0
	}
	at, every := q.pieceAt(q.frames[q.head].tick)
	if q.tick <= at || every <= 0 || (q.tick-at)%every != 0 {
		return 0
	}
	keep := q.head
	for keep < len(q.frames) && q.frames[keep].tick < at {
		keep++
	}
	for i := keep; i < len(q.frames); i++ {
		q.releaseLocked(q.frames[i])
	}
	clear(q.frames[keep:])
	q.frames = q.frames[:keep]
	last := q.taken
	if keep > q.head {
		last = q.frames[keep-1].tick
	}
	return q.tick - 1 - last
}

func (q *broadcastFrameQueue) releaseLocked(f broadcastQueuedFrame) {
	f.frame.ReleaseVideo()
	q.room.Release(f.charge)
	if f.guaranteed {
		q.guaranteedUsed--
	}
}

func (q *broadcastFrameQueue) close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.closed = true
	q.held.ReleaseVideo()
	q.heldPolicy = nil
	for _, frame := range q.frames[q.head:] {
		q.releaseLocked(frame)
	}
	q.frames = nil
	q.head = 0
	q.room.Close()
	if q.releaseGuarantee != nil {
		q.releaseGuarantee()
		q.releaseGuarantee = nil
	}
}

func mergeBroadcastTags(a, b []any) []any {
	out := append([]any(nil), a...)
	for _, tag := range b {
		found := false
		for _, old := range out {
			if old == tag {
				found = true
				break
			}
		}
		if !found {
			out = append(out, tag)
		}
	}
	return out
}

// setTolerance sets how many ticks of encoder backlog the published lead
// absorbs before the queue degrades pictures (see push).
func (q *broadcastFrameQueue) setTolerance(ticks int) {
	q.mu.Lock()
	q.tolerance = ticks
	q.mu.Unlock()
}
