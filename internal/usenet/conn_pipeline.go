package usenet

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/yenc"
)

// errPipelineUnanswered identifies a command stranded behind an earlier failed
// response. It has not consumed its own article retry budget.
var errPipelineUnanswered = errors.New("nntp: pipeline reply not reached")

func (c *Conn) bodyPipelineStarted(ctx context.Context, ids []string, opt *yenc.DecodeOptions, progress func(yenc.Header, []byte), started func(), depth int, next func(int) (string, func(error)), abandoned, canDrain func() bool, deliver func(int, *yenc.Part, error)) {
	type command struct {
		id, normalized string
		sent           time.Time
	}
	pending := make([]command, len(ids), max(len(ids), depth))
	fail := func(index int, err error) {
		for offset := range pending {
			replyErr := err
			if offset > 0 {
				replyErr = fmt.Errorf("%w: %w", errPipelineUnanswered, err)
			}
			deliver(index+offset, nil, replyErr)
		}
	}
	if len(ids) == 0 {
		return
	}
	if len(ids) > 16 || depth > 16 || c.inBody {
		fail(0, errors.New("nntp: invalid BODY pipeline window"))
		return
	}
	for i, id := range ids {
		normalized, err := normalizeMessageID(id)
		if err != nil {
			fail(0, err)
			return
		}
		pending[i] = command{id: id, normalized: normalized}
	}
	end, err := c.begin(ctx, c.commandTimeout)
	if err != nil {
		fail(0, err)
		return
	}
	c.bodyStarted = false
	start := time.Now()
	for i := range pending {
		pending[i].sent = start
		if err = c.writeBody(pending[i].normalized); err != nil {
			break
		}
	}
	if err == nil {
		err = c.w.Flush()
	}
	if err = end(err); err != nil {
		c.broken = true
		fail(0, err)
		return
	}
	if started != nil {
		started()
	}
	for i := 0; len(pending) > 0; i++ {
		c.bodyStarted = false
		c.firstBody, c.firstBodyMeasured = 0, false
		if !c.broken && next != nil && len(pending) < depth && ctx.Err() == nil {
			if id, result := next(len(pending)); result != nil {
				normalized, normalizeErr := normalizeMessageID(id)
				if normalizeErr != nil {
					result(normalizeErr)
				} else {
					pending = append(pending, command{id: id, normalized: normalized, sent: time.Now()})
					writeErr := c.sendBodyTail(ctx, normalized)
					result(writeErr)
					if writeErr != nil {
						c.broken = true
						fail(i, writeErr)
						return
					}
				}
			}
		}
		reply := pending[0]
		last := len(pending) == 1
		drainAllowed := func() bool {
			// When the whole window was cancelled, the replies behind
			// this one are unread too. There is no socket to salvage.
			return (last || ctx.Err() == nil) && context.Cause(ctx) != errPrefetchYield &&
				(canDrain == nil || canDrain())
		}
		end, err = c.beginInterrupt(ctx, c.commandTimeout, true, func() bool {
			return c.bodyStarted && drainAllowed()
		})
		if err != nil {
			c.broken = true
			fail(i, err)
			return
		}
		code, msg, err := c.readBodyStatus()
		c.lastRTT = time.Since(reply.sent)
		if err != nil {
			c.broken = true
			fail(i, end(err))
			return
		}
		if code != 222 {
			err = end(&ProtocolError{Cmd: "BODY", Code: code, Msg: msg})
			// Unknown successful responses may have a multiline payload: never infer
			// framing. 400 explicitly announces connection closure.
			if code == 400 || code < 400 {
				c.broken = true
				fail(i, err)
				return
			}
			deliver(i, nil, err)
			pending = pending[1:]
			continue
		}
		c.bodyStarted = true
		c.bodyInput.start(c.r.Buffered(), func() bool {
			return ctx.Err() != nil || abandoned != nil && abandoned()
		}, drainAllowed)
		c.inBody = true
		br := &BodyReader{c: c, end: end}
		if i == 0 && len(ids) == 1 {
			// Time to the first body byte, without consuming it; a stall
			// later in the body belongs to the transfer. Peek takes bufio's
			// read error, so it fails the body here as the decoder would.
			if _, err := c.r.Peek(1); err != nil {
				if err == io.EOF {
					err = io.ErrUnexpectedEOF
				}
				br.finish(err)
				fail(i, br.ioErr)
				return
			}
			c.firstBody, c.firstBodyMeasured = time.Since(start), true
		}
		var part *yenc.Part
		var derr error
		if progress == nil {
			part, derr = decodeBody(br, opt)
		} else {
			part, derr = decodeProgressiveBody(br, opt, msg, reply.normalized, progress)
		}
		cerr := br.Close()
		if br.ioErr != nil {
			fail(i, br.ioErr)
			return
		}
		if cerr != nil {
			fail(i, cerr)
			return
		}
		if derr != nil {
			deliver(i, part, fmt.Errorf("%w: %s: %w", ErrCorrupt, reply.id, derr))
		} else {
			deliver(i, part, nil)
		}
		pending = pending[1:]
	}
}

func (c *Conn) writeBody(id string) error {
	if c.onCommand != nil && (c.traceEnabled == nil || c.traceEnabled()) {
		c.onCommand("BODY " + id)
	}
	_, err := c.w.WriteString("BODY " + id + "\r\n")
	return err
}

func (c *Conn) sendBodyTail(ctx context.Context, id string) error {
	end, err := c.begin(ctx, c.commandTimeout)
	if err != nil {
		return err
	}
	if err = c.writeBody(id); err == nil {
		err = c.w.Flush()
	}
	return end(err)
}

// Only a matching BODY echo may publish a prefix. A provider that cannot
// identify the reply still takes the ordinary checked decoder path.
func decodeProgressiveBody(br *BodyReader, opt *yenc.DecodeOptions, msg, id string, progress func(yenc.Header, []byte)) (*yenc.Part, error) {
	_, msgID, _ := strings.Cut(msg, "<")
	echo, _, closed := strings.Cut(msgID, ">")
	if opt == nil || !closed || echo != id[1:len(id)-1] {
		return decodeBody(br, opt)
	}
	reported := false
	part, err := yenc.DecodeLines(yenc.ProgressLines(br, opt.MaxSize, func(h yenc.Header, data []byte) {
		reported = true
		progress(h, data)
	}), opt)
	if !reported {
		return part, err
	}
	if err != nil {
		return nil, err
	}
	if !checkedArticleCRC(part) {
		return nil, errors.New("reported article prefix has no checked CRC")
	}
	return part, nil
}

const (
	cancelledBodyDrainBytes = 1 << 20
	bodyDrainProgressWindow = 100 * time.Millisecond
)

var (
	errBodyDrainLimit   = errors.New("nntp: cancelled BODY exceeds drain limit")
	errBodyDrainSkipped = errors.New("nntp: cancelled BODY drain skipped")
)

func isBodyDrainError(err error) bool {
	return errors.Is(err, errBodyDrainLimit) || errors.Is(err, errBodyDrainSkipped)
}

// bodyDrainReader permits further wire reads only for a recently progressing
// yEnc BODY with a bounded remainder. The actual drain has its own hard cap.
type bodyDrainReader struct {
	io.Reader
	conn         *Conn
	stopErr      error
	abandoned    func() bool
	canDrain     func() bool
	resume       func() error
	lastProgress time.Time
	drainUntil   time.Time
	readBytes    int64
	headerBytes  int64
	wireLimit    int64
	remaining    int
	header       yenc.Header
	headerKnown  bool
}

func (r *bodyDrainReader) start(buffered int, abandoned, canDrain func() bool) {
	r.abandoned, r.canDrain = abandoned, canDrain
	r.lastProgress, r.drainUntil = time.Time{}, time.Time{}
	r.readBytes, r.headerBytes, r.wireLimit = int64(buffered), 0, 0
	r.remaining, r.headerKnown = cancelledBodyDrainBytes, false
	r.header = yenc.Header{}
	if buffered > 0 {
		r.lastProgress = time.Now()
	}
}

func (r *bodyDrainReader) observeLine(line []byte) {
	if r.abandoned == nil || r.wireLimit != 0 {
		return
	}
	if !r.headerKnown {
		r.headerBytes += int64(len(line))
		if bytes.HasPrefix(line, []byte("=ybegin ")) {
			h, err := yenc.ParseBegin(bytes.TrimRight(line, "\r\n"))
			if err == nil {
				r.header, r.headerKnown = h, true
			}
		}
		return
	}
	if bytes.HasPrefix(line, []byte("=ypart ")) {
		r.headerBytes += int64(len(line))
		if yenc.ParsePart(bytes.TrimRight(line, "\r\n"), &r.header) != nil {
			r.headerKnown = false
			return
		}
	} else if r.header.Part != 0 {
		return
	}
	size := r.header.PartSize()
	if size >= 0 && size <= (1<<62)-(64<<10) {
		r.wireLimit = maxEncodedBody(size)
	}
}

func (r *bodyDrainReader) Read(p []byte) (int, error) {
	if r.stopErr != nil {
		return 0, r.stopErr
	}
	draining := r.abandoned != nil && r.abandoned()
	if draining {
		if r.canDrain != nil && !r.canDrain() || r.readBytes <= r.headerBytes ||
			r.wireLimit == 0 || time.Since(r.lastProgress) > bodyDrainProgressWindow {
			return r.stop(errBodyDrainSkipped)
		}
		if r.remaining == 0 || r.wireLimit-r.readBytes > int64(r.remaining) {
			return r.stop(errBodyDrainLimit)
		}
		if r.resume != nil {
			if err := r.resume(); err != nil {
				return 0, err
			}
		}
		p = p[:min(len(p), r.remaining)]
	}
	n, err := r.Reader.Read(p)
	if n == 0 && err != nil && r.abandoned != nil && r.abandoned() {
		// Cancellation caught an actual blocked read. A decoder that
		// probes the buffer again must not restart this stalled drain.
		return r.stop(err)
	}
	if r.abandoned != nil && n > 0 {
		r.readBytes += int64(n)
		r.lastProgress = time.Now()
		if draining {
			r.remaining -= n
		}
	}
	return n, err
}

func (r *bodyDrainReader) stop(err error) (int, error) {
	// A speculative Peek can consume a bufio error. Keep the decision
	// here so a subsequent read cannot resume an abandoned reply.
	r.stopErr = err
	r.conn.broken = true
	return 0, err
}

func minDeadline(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
