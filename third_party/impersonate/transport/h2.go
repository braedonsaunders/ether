package transport

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"

	"github.com/AIOStreams/impersonate/internal/hpackenc"
	"github.com/AIOStreams/impersonate/profile"
)

// Headers HTTP/2 forbids (RFC 9113 8.2.2); Host becomes :authority.
var connectionHeaders = map[string]bool{
	"connection": true, "host": true, "keep-alive": true, "proxy-connection": true,
	"transfer-encoding": true, "upgrade": true,
}

// h2Conn is one HTTP/2 connection. Writes go through wmu; everything the read
// loop and the streams share goes through mu.
type h2Conn struct {
	pool     *pool
	conn     net.Conn
	settings *profile.HTTP2

	wmu    sync.Mutex
	framer *http2.Framer
	bw     interface{ Flush() error }
	enc    *hpackenc.Encoder
	block  []byte

	mu            sync.Mutex
	cond          *sync.Cond
	streams       map[uint32]*h2Stream
	nextID        uint32
	active        int
	maxStreams    uint32
	peerSettings  bool
	peerWindow    int32 // the peer's initial stream window
	peerMaxFrame  uint32
	sendWindow    int32 // our connection send window
	recvUnacked   uint32
	recvThreshold uint32
	streamWindow  uint32
	updateRatio   uint32
	probe         rttProbe
	goAway        bool
	closed        bool
	err           error
	idleSince     time.Time
}

func newH2Conn(p *pool, conn net.Conn, maxHeaderBytes int64) (*h2Conn, error) {
	s := p.profile.HTTP2
	bw := newBufferedWriter(conn)
	c := &h2Conn{
		pool:         p,
		conn:         conn,
		settings:     s,
		bw:           bw,
		framer:       http2.NewFramer(bw, bufio.NewReaderSize(conn, 32<<10)),
		enc:          hpackenc.NewEncoder(s.HPACK),
		streams:      map[uint32]*h2Stream{},
		nextID:       s.FirstStreamID,
		maxStreams:   100,
		peerWindow:   65535,
		peerMaxFrame: 16384,
		sendWindow:   65535,
		streamWindow: 65535,
		idleSince:    time.Now(),
	}
	c.cond = sync.NewCond(&c.mu)
	if v, ok := s.Setting(http2.SettingInitialWindowSize); ok {
		c.streamWindow = v
	}
	c.updateRatio = max(s.WindowUpdateRatio, 2)
	c.recvThreshold = (65535 + s.ConnectionWindow) / c.updateRatio
	c.probe.burst = 4
	c.framer.ReadMetaHeaders = hpack.NewDecoder(65536, nil)
	c.framer.MaxHeaderListSize = 1 << 20
	if maxHeaderBytes > 0 && maxHeaderBytes < int64(c.framer.MaxHeaderListSize) {
		c.framer.MaxHeaderListSize = uint32(maxHeaderBytes)
	}
	c.framer.SetMaxReadFrameSize(1 << 24)

	// The preface, SETTINGS and connection WINDOW_UPDATE go out together.
	if _, err := io.WriteString(bw, http2.ClientPreface); err != nil {
		return nil, err
	}
	if err := c.framer.WriteSettings(s.Settings...); err != nil {
		return nil, err
	}
	if s.ConnectionWindow > 0 {
		if err := c.framer.WriteWindowUpdate(0, s.ConnectionWindow); err != nil {
			return nil, err
		}
	}
	if err := bw.Flush(); err != nil {
		return nil, err
	}
	go c.readLoop()
	return c, nil
}

func (c *h2Conn) reserve() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.goAway || uint32(c.active) >= c.maxStreams || c.nextID > 1<<31-2 {
		return false
	}
	c.active++
	return true
}

func (c *h2Conn) unreserve() {
	c.mu.Lock()
	c.active--
	if c.active == 0 {
		c.idleSince = time.Now()
	}
	c.mu.Unlock()
}

func (c *h2Conn) idleFor(now time.Time) time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active > 0 {
		return 0
	}
	return now.Sub(c.idleSince)
}

func (c *h2Conn) roundTrip(ctx context.Context, req *Request) (*Response, error) {
	if c.settings.WaitForSettings {
		if err := c.waitForSettings(ctx); err != nil {
			c.unreserve()
			return nil, err
		}
	}
	s, err := c.openStream(req)
	if err != nil {
		c.unreserve()
		return nil, err
	}
	if len(req.Body) > 0 {
		if err := c.writeBody(ctx, s, req.Body); err != nil {
			s.reset(http2.ErrCodeCancel, err)
			return nil, err
		}
	}
	select {
	case <-s.headers:
	case <-ctx.Done():
		s.reset(http2.ErrCodeCancel, ctx.Err())
		return nil, ctx.Err()
	}
	if s.resp == nil {
		return nil, s.failure()
	}
	stop := context.AfterFunc(ctx, func() { s.reset(http2.ErrCodeCancel, ctx.Err()) })
	s.stopCancel = stop
	return s.resp, nil
}

func (c *h2Conn) waitForSettings(ctx context.Context) error {
	stop := context.AfterFunc(ctx, func() {
		c.mu.Lock()
		c.cond.Broadcast()
		c.mu.Unlock()
	})
	defer stop()
	c.mu.Lock()
	defer c.mu.Unlock()
	for !c.peerSettings && !c.closed && ctx.Err() == nil {
		c.cond.Wait()
	}
	if c.closed {
		return c.err
	}
	return ctx.Err()
}

// Stream ids are taken under the write lock so they go out in order.
func (c *h2Conn) openStream(req *Request) (*h2Stream, error) {
	fields := c.headerFields(req)
	c.wmu.Lock()
	defer c.wmu.Unlock()
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, c.err
	}
	id := c.nextID
	c.nextID += 2
	s := newStream(c, id, c.peerWindow)
	c.streams[id] = s
	maxFrame := c.peerMaxFrame
	c.mu.Unlock()

	c.block = c.enc.Encode(c.block[:0], fields)
	block := c.block
	first := block
	if uint32(len(first)) > maxFrame {
		first = first[:maxFrame]
	}
	params := http2.HeadersFrameParam{
		StreamID:      id,
		BlockFragment: first,
		EndStream:     len(req.Body) == 0,
		EndHeaders:    len(first) == len(block),
	}
	if p := c.settings.Priority; p != nil {
		params.Priority = *p
	}
	err := c.framer.WriteHeaders(params)
	for rest := block[len(first):]; err == nil && len(rest) > 0; {
		chunk := rest
		if uint32(len(chunk)) > maxFrame {
			chunk = chunk[:maxFrame]
		}
		rest = rest[len(chunk):]
		err = c.framer.WriteContinuation(id, len(rest) == 0, chunk)
	}
	if err == nil {
		err = c.bw.Flush()
	}
	if err != nil {
		c.close(err)
		return nil, err
	}
	return s, nil
}

func (c *h2Conn) headerFields(req *Request) []hpack.HeaderField {
	authority, ok := req.header("Host")
	if !ok {
		authority = req.URL.Host
	}
	pseudo := map[string]string{
		":method":    req.Method,
		":scheme":    req.URL.Scheme,
		":authority": authority,
		":path":      req.target(),
	}
	fields := make([]hpack.HeaderField, 0, len(c.settings.PseudoHeaders)+len(req.Header)+len(c.settings.ExtraHeaders)+1)
	for _, name := range c.settings.PseudoHeaders {
		fields = append(fields, hpack.HeaderField{Name: name, Value: pseudo[name]})
	}
	seen := map[string]bool{}
	for _, h := range req.Header {
		name := strings.ToLower(h[0])
		if connectionHeaders[name] || (name == "te" && !strings.EqualFold(h[1], "trailers")) {
			continue
		}
		seen[name] = true
		fields = append(fields, hpack.HeaderField{Name: name, Value: h[1], Sensitive: req.SingleUse && (name == "authorization" || name == "cookie" || name == "proxy-authorization")})
	}
	if len(req.Body) > 0 && !seen["content-length"] {
		fields = append(fields, hpack.HeaderField{Name: "content-length", Value: strconv.Itoa(len(req.Body))})
	}
	for _, h := range c.settings.ExtraHeaders {
		if !seen[h[0]] {
			fields = append(fields, hpack.HeaderField{Name: h[0], Value: h[1]})
		}
	}
	return fields
}

func (c *h2Conn) writeBody(ctx context.Context, s *h2Stream, body []byte) error {
	stop := context.AfterFunc(ctx, func() {
		c.mu.Lock()
		c.cond.Broadcast()
		c.mu.Unlock()
	})
	defer stop()
	for len(body) > 0 {
		c.mu.Lock()
		for !c.closed && !s.closed && ctx.Err() == nil && (c.sendWindow <= 0 || s.sendWindow <= 0) {
			c.cond.Wait()
		}
		if c.closed || s.closed || ctx.Err() != nil {
			c.mu.Unlock()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errConnClosed
		}
		n := min(int32(len(body)), c.sendWindow, s.sendWindow, int32(c.peerMaxFrame))
		c.sendWindow -= n
		s.sendWindow -= n
		c.mu.Unlock()

		c.wmu.Lock()
		err := c.framer.WriteData(s.id, int(n) == len(body), body[:n])
		if err == nil {
			err = c.bw.Flush()
		}
		c.wmu.Unlock()
		if err != nil {
			c.close(err)
			return err
		}
		body = body[n:]
	}
	return nil
}

func (c *h2Conn) readLoop() {
	for {
		f, err := c.framer.ReadFrame()
		if err != nil {
			c.close(err)
			return
		}
		if err := c.handle(f); err != nil {
			c.close(err)
			return
		}
	}
}

func (c *h2Conn) handle(f http2.Frame) error {
	switch f := f.(type) {
	case *http2.SettingsFrame:
		if f.IsAck() {
			return nil
		}
		c.applySettings(f)
		return c.write(func() error { return c.framer.WriteSettingsAck() })
	case *http2.MetaHeadersFrame:
		if s := c.stream(f.StreamID); s != nil {
			s.onHeaders(f)
		}
		return c.probeRTT()
	case *http2.DataFrame:
		if err := c.probeRTT(); err != nil {
			return err
		}
		return c.onData(f)
	case *http2.WindowUpdateFrame:
		c.mu.Lock()
		if f.StreamID == 0 {
			c.sendWindow += int32(f.Increment)
		} else if s := c.streams[f.StreamID]; s != nil {
			s.sendWindow += int32(f.Increment)
		}
		c.cond.Broadcast()
		c.mu.Unlock()
	case *http2.PingFrame:
		if f.IsAck() {
			c.probeAcked(f.Data)
			return nil
		}
		data := f.Data
		return c.write(func() error { return c.framer.WritePing(true, data) })
	case *http2.RSTStreamFrame:
		if s := c.stream(f.StreamID); s != nil {
			s.fail(http2.StreamError{StreamID: f.StreamID, Code: f.ErrCode})
		}
	case *http2.GoAwayFrame:
		c.mu.Lock()
		c.goAway = true
		var refused []*h2Stream
		for id, s := range c.streams {
			if id > f.LastStreamID {
				refused = append(refused, s)
			}
		}
		c.mu.Unlock()
		c.pool.removeH2(c)
		for _, s := range refused {
			s.fail(errGoAway)
		}
	case *http2.PushPromiseFrame:
		id := f.PromiseID
		return c.write(func() error { return c.framer.WriteRSTStream(id, http2.ErrCodeRefusedStream) })
	}
	return nil
}

func (c *h2Conn) applySettings(f *http2.SettingsFrame) {
	var tableSize *uint32
	defer func() {
		if tableSize != nil {
			c.wmu.Lock()
			c.enc.SetMaxDynamicTableSize(*tableSize)
			c.wmu.Unlock()
		}
	}()
	c.mu.Lock()
	defer c.mu.Unlock()
	_ = f.ForeachSetting(func(s http2.Setting) error {
		switch s.ID {
		case http2.SettingMaxConcurrentStreams:
			c.maxStreams = s.Val
		case http2.SettingInitialWindowSize:
			delta := int32(s.Val) - c.peerWindow
			c.peerWindow = int32(s.Val)
			for _, st := range c.streams {
				st.sendWindow += delta
			}
		case http2.SettingMaxFrameSize:
			c.peerMaxFrame = s.Val
		case http2.SettingHeaderTableSize:
			size := s.Val
			tableSize = &size
		}
		return nil
	})
	c.peerSettings = true
	c.cond.Broadcast()
}

func (c *h2Conn) onData(f *http2.DataFrame) error {
	s := c.stream(f.StreamID)
	data := f.Data()
	// Padding counts against the window but is never read, so return it now.
	if padding := f.Length - uint32(len(data)); padding > 0 || s == nil {
		returned := padding
		if s == nil {
			returned = f.Length
		}
		c.consumed(nil, returned, false)
	}
	if s == nil {
		return nil
	}
	s.onData(data, f.StreamEnded())
	return nil
}

// Pings count down from -1.
type rttProbe struct {
	inFlight bool
	sentAt   time.Time
	burst    int
	counter  int64
	minRTT   time.Duration
}

func (c *h2Conn) probeRTT() error {
	if !c.settings.ProbeRTT {
		return nil
	}
	now := time.Now()
	c.mu.Lock()
	p := &c.probe
	if p.inFlight || (p.burst == 0 && now.Sub(p.sentAt) < 2*time.Second) {
		c.mu.Unlock()
		return nil
	}
	if p.burst > 0 {
		p.burst--
	}
	p.counter--
	p.inFlight, p.sentAt = true, now
	var payload [8]byte
	binary.BigEndian.PutUint64(payload[:], uint64(p.counter))
	var update uint32
	if c.settings.ReturnWindowWithProbe {
		update, c.recvUnacked = c.recvUnacked, 0
	}
	c.mu.Unlock()
	return c.write(func() error {
		if update > 0 {
			if err := c.framer.WriteWindowUpdate(0, update); err != nil {
				return err
			}
		}
		return c.framer.WritePing(false, payload)
	})
}

func (c *h2Conn) probeAcked(payload [8]byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	p := &c.probe
	if !p.inFlight || int64(binary.BigEndian.Uint64(payload[:])) != p.counter {
		return
	}
	p.inFlight = false
	if rtt := time.Since(p.sentAt); p.minRTT == 0 || rtt < p.minRTT {
		p.minRTT = rtt
	}
}

const maxStreamWindow = 16 << 20

// ended means the peer sent the whole body, so its stream needs no window.
func (c *h2Conn) consumed(s *h2Stream, n uint32, ended bool) {
	now := time.Now()
	c.mu.Lock()
	c.recvUnacked += n
	var connUpdate, streamUpdate uint32
	if c.recvUnacked >= c.recvThreshold {
		connUpdate, c.recvUnacked = c.recvUnacked, 0
	}
	if s != nil && !ended {
		s.unacked += n
		if s.unacked >= s.window/c.updateRatio {
			streamUpdate = s.unacked
			// Grows while data arrives faster than a window per round trip.
			rtt, elapsed := c.probe.minRTT, now.Sub(s.lastUpdate)
			if c.settings.ScaleStreamWindow && s.window < maxStreamWindow && rtt > 0 &&
				float64(s.unacked)*float64(rtt) > float64(s.window)*float64(elapsed) {
				grown := min(s.window*2, maxStreamWindow)
				streamUpdate += grown - s.window
				s.window = grown
			}
			s.unacked, s.lastUpdate = 0, now
		}
	}
	c.mu.Unlock()
	if connUpdate == 0 && streamUpdate == 0 {
		return
	}
	_ = c.write(func() error {
		if connUpdate > 0 {
			if err := c.framer.WriteWindowUpdate(0, connUpdate); err != nil {
				return err
			}
		}
		if streamUpdate > 0 {
			return c.framer.WriteWindowUpdate(s.id, streamUpdate)
		}
		return nil
	})
}

func (c *h2Conn) write(fn func() error) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if err := fn(); err != nil {
		return err
	}
	return c.bw.Flush()
}

func (c *h2Conn) stream(id uint32) *h2Stream {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.streams[id]
}

func (c *h2Conn) forget(s *h2Stream) {
	c.mu.Lock()
	_, ok := c.streams[s.id]
	delete(c.streams, s.id)
	c.mu.Unlock()
	if ok {
		c.unreserve()
	}
}

func (c *h2Conn) close(err error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	c.err = errConnClosed
	if err != nil && !errors.Is(err, io.EOF) {
		c.err = fmt.Errorf("%w: %v", errConnClosed, err)
	}
	streams := make([]*h2Stream, 0, len(c.streams))
	for _, s := range c.streams {
		streams = append(streams, s)
	}
	c.cond.Broadcast()
	c.mu.Unlock()
	c.conn.Close()
	c.pool.removeH2(c)
	for _, s := range streams {
		s.fail(c.err)
	}
}

type h2Stream struct {
	conn       *h2Conn
	id         uint32
	headers    chan struct{}
	resp       *Response
	stopCancel func() bool

	// Guarded by conn.mu.
	sendWindow int32
	window     uint32
	unacked    uint32
	lastUpdate time.Time
	closed     bool

	mu      sync.Mutex
	cond    *sync.Cond
	buf     bytes.Buffer
	ended   bool
	eofRead bool
	err     error
	once    sync.Once
}

func newStream(c *h2Conn, id uint32, window int32) *h2Stream {
	s := &h2Stream{conn: c, id: id, headers: make(chan struct{}), sendWindow: window, window: c.streamWindow, lastUpdate: time.Now()}
	s.cond = sync.NewCond(&s.mu)
	return s
}

func (s *h2Stream) onHeaders(f *http2.MetaHeadersFrame) {
	if f.Truncated {
		s.reset(http2.ErrCodeProtocol, errors.New("HTTP/2 response headers too large"))
		return
	}
	if s.resp != nil {
		if f.StreamEnded() {
			s.onData(nil, true)
		}
		return
	}
	status := f.PseudoValue("status")
	code, err := strconv.Atoi(status)
	if err != nil {
		s.reset(http2.ErrCodeProtocol, fmt.Errorf("bad :status %q", status))
		return
	}
	if code >= 100 && code < 200 {
		return
	}
	var header [][2]string
	for _, field := range f.RegularFields() {
		header = append(header, [2]string{field.Name, field.Value})
	}
	resp := &Response{
		StatusCode: code,
		Status:     http.StatusText(code),
		Protocol:   "h2",
		Header:     header,
		Body:       &h2Body{s: s},
	}
	if f.StreamEnded() {
		s.onData(nil, true)
	}
	// fail closes headers too; a stream that failed first gets no response.
	s.once.Do(func() {
		s.resp = resp
		close(s.headers)
	})
}

func (s *h2Stream) onData(data []byte, end bool) {
	s.mu.Lock()
	s.buf.Write(data)
	if end {
		s.ended = true
	}
	s.cond.Broadcast()
	s.mu.Unlock()
}

func (s *h2Stream) fail(err error) {
	s.mu.Lock()
	if s.err == nil {
		s.err = err
	}
	s.cond.Broadcast()
	s.mu.Unlock()
	s.conn.mu.Lock()
	s.closed = true
	s.conn.mu.Unlock()
	s.once.Do(func() { close(s.headers) })
	s.conn.forget(s)
}

func (s *h2Stream) failure() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	return errConnClosed
}

func (s *h2Stream) reset(code http2.ErrCode, err error) {
	s.mu.Lock()
	finished := s.eofRead || s.err != nil
	s.mu.Unlock()
	if finished {
		return
	}
	_ = s.conn.write(func() error { return s.conn.framer.WriteRSTStream(s.id, code) })
	s.fail(err)
}

type h2Body struct {
	s *h2Stream
}

func (b *h2Body) Read(p []byte) (int, error) {
	s := b.s
	s.mu.Lock()
	for s.buf.Len() == 0 && !s.ended && s.err == nil {
		s.cond.Wait()
	}
	if s.buf.Len() > 0 {
		n, _ := s.buf.Read(p)
		ended := s.ended
		eof := ended && s.buf.Len() == 0
		if eof {
			s.eofRead = true
		}
		s.mu.Unlock()
		s.conn.consumed(s, uint32(n), ended)
		if eof {
			b.done()
		}
		return n, nil
	}
	err := s.err
	if err == nil {
		s.eofRead = true
		err = io.EOF
	}
	s.mu.Unlock()
	if err == io.EOF {
		b.done()
	}
	return 0, err
}

func (b *h2Body) done() {
	if b.s.stopCancel != nil {
		b.s.stopCancel()
	}
	b.s.conn.forget(b.s)
}

func (b *h2Body) Close() error {
	b.s.reset(http2.ErrCodeCancel, errors.New("response body closed"))
	if b.s.stopCancel != nil {
		b.s.stopCancel()
	}
	return nil
}
