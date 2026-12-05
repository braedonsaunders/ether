package transport

import (
	"bufio"
	"context"
	"sync"
	"time"

	"github.com/AIOStreams/impersonate/profile"
)

type pool struct {
	client  *Client
	key     poolKey
	profile *profile.Profile

	mu      sync.Mutex
	h2      []*h2Conn
	idle    []*h1Conn
	dialing *dialCall
}

// Requests arriving mid-dial wait for it, so a burst shares one HTTP/2
// connection.
type dialCall struct {
	done chan struct{}
	h2   *h2Conn
}

// The bool is whether the connection was used before.
func (p *pool) get(ctx context.Context, req *Request) (conn, bool, error) {
	for {
		p.mu.Lock()
		if c := p.reserveH2(); c != nil {
			p.mu.Unlock()
			return c, true, nil
		}
		if c := p.popIdle(); c != nil {
			p.mu.Unlock()
			return c, true, nil
		}
		if call := p.dialing; call != nil {
			p.mu.Unlock()
			select {
			case <-call.done:
				if call.h2 != nil {
					continue
				}
			case <-ctx.Done():
				return nil, false, ctx.Err()
			}
			p.mu.Lock()
		}
		var call *dialCall
		if p.mayNegotiateH2() {
			call = &dialCall{done: make(chan struct{})}
			p.dialing = call
		}
		p.mu.Unlock()

		c, err := p.dial(ctx, req)

		p.mu.Lock()
		if call != nil {
			p.dialing = nil
			if h2, ok := c.(*h2Conn); ok && err == nil {
				call.h2 = h2
				h2.reserve()
				p.h2 = append(p.h2, h2)
			}
			close(call.done)
		}
		p.mu.Unlock()
		return c, false, err
	}
}

func (p *pool) mayNegotiateH2() bool {
	return p.profile.HTTP2 != nil && p.key.scheme == "https"
}

func (p *pool) reserveH2() *h2Conn {
	for _, c := range p.h2 {
		if c.reserve() {
			return c
		}
	}
	return nil
}

func (p *pool) popIdle() *h1Conn {
	now := time.Now()
	for len(p.idle) > 0 {
		c := p.idle[len(p.idle)-1]
		p.idle = p.idle[:len(p.idle)-1]
		if now.Sub(c.idleSince) < p.profile.IdleTimeout && c.alive() {
			return c
		}
		c.conn.Close()
	}
	return nil
}

func (p *pool) dial(ctx context.Context, req *Request) (conn, error) {
	raw, err := p.client.dial(ctx, req)
	if err != nil {
		return nil, err
	}
	if req.URL.Scheme == "http" {
		return newH1Conn(p, raw), nil
	}
	handshakeCtx, cancel := req.handshakeContext(ctx)
	stop := context.AfterFunc(handshakeCtx, func() { raw.Close() })
	tlsConn, err := p.client.handshake(handshakeCtx, raw, p.profile, req.URL.Hostname())
	stop()
	if ctxErr := handshakeCtx.Err(); ctxErr != nil {
		err = ctxErr
	}
	cancel()
	if err != nil {
		raw.Close()
		return nil, err
	}
	if tlsConn.ConnectionState().NegotiatedProtocol == "h2" && p.profile.HTTP2 != nil {
		stop := context.AfterFunc(ctx, func() { raw.Close() })
		h2, err := newH2Conn(p, tlsConn, req.MaxResponseHeaderBytes)
		stop()
		if err != nil {
			raw.Close()
		}
		return h2, err
	}
	return newH1Conn(p, tlsConn), nil
}

func (p *pool) release(c *h1Conn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	c.idleSince = time.Now()
	p.idle = append(p.idle, c)
}

func (p *pool) removeH2(c *h2Conn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, h := range p.h2 {
		if h == c {
			p.h2 = append(p.h2[:i], p.h2[i+1:]...)
			return
		}
	}
}

func (p *pool) closeIdle(now time.Time) {
	p.mu.Lock()
	idle := p.idle[:0]
	for _, c := range p.idle {
		if now.Sub(c.idleSince) >= p.profile.IdleTimeout {
			c.conn.Close()
		} else {
			idle = append(idle, c)
		}
	}
	p.idle = idle
	var expired []*h2Conn
	for _, c := range p.h2 {
		if c.idleFor(now) >= p.profile.IdleTimeout {
			expired = append(expired, c)
		}
	}
	p.mu.Unlock()
	for _, c := range expired {
		c.close(errConnClosed)
	}
}

func (p *pool) closeAll() {
	p.mu.Lock()
	idle, h2 := p.idle, p.h2
	p.idle, p.h2 = nil, nil
	p.mu.Unlock()
	for _, c := range idle {
		c.conn.Close()
	}
	for _, c := range h2 {
		c.close(errConnClosed)
	}
}

func newBufferedWriter(c interface{ Write([]byte) (int, error) }) *bufio.Writer {
	return bufio.NewWriterSize(c, 4<<10)
}
