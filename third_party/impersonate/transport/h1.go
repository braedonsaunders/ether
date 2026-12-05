package transport

import (
	"bufio"
	"context"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const defaultResponseHeaderLimit = 10 << 20

var errResponseHeadersTooLarge = errors.New("response headers exceed configured limit")

type h1Conn struct {
	pool      *pool
	conn      net.Conn
	reader    *io.LimitedReader
	br        *bufio.Reader
	bw        *bufio.Writer
	idleSince time.Time
}

func newH1Conn(p *pool, c net.Conn) *h1Conn {
	reader := &io.LimitedReader{R: c, N: math.MaxInt64}
	return &h1Conn{pool: p, conn: c, reader: reader, br: bufio.NewReader(reader), bw: newBufferedWriter(c)}
}

func (r *Request) responseHeaderLimit() int64 {
	if r.MaxResponseHeaderBytes > 0 {
		return r.MaxResponseHeaderBytes
	}
	return defaultResponseHeaderLimit
}

// A server that closed an idle connection leaves EOF to read.
func (c *h1Conn) alive() bool {
	if c.br.Buffered() > 0 {
		return false
	}
	_ = c.conn.SetReadDeadline(time.Now().Add(time.Millisecond))
	_, err := c.br.Peek(1)
	_ = c.conn.SetReadDeadline(time.Time{})
	return isTimeout(err)
}

func (c *h1Conn) roundTrip(ctx context.Context, req *Request) (*Response, error) {
	stop := context.AfterFunc(ctx, func() { c.conn.Close() })
	resp, err := c.exchange(req)
	if err != nil {
		stop()
		c.conn.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	body := &h1Body{conn: c, body: resp.Body, stop: stop, reusable: c.reusable(req, resp)}
	protocol := "http/1.1"
	if resp.ProtoMinor == 0 {
		protocol = "http/1.0"
	}
	return &Response{
		StatusCode: resp.StatusCode,
		Status:     strings.TrimSpace(strings.TrimPrefix(resp.Status, strconv.Itoa(resp.StatusCode))),
		Protocol:   protocol,
		Header:     flattenHeader(resp.Header),
		Body:       body,
	}, nil
}

func (c *h1Conn) exchange(req *Request) (*http.Response, error) {
	if err := c.writeRequest(req); err != nil {
		return nil, err
	}
	if req.ResponseHeaderTimeout > 0 {
		if err := c.conn.SetReadDeadline(time.Now().Add(req.ResponseHeaderTimeout)); err != nil {
			return nil, err
		}
		defer c.conn.SetReadDeadline(time.Time{})
	}
	// Apply one limit to the status line and headers of all informational
	// responses plus the final response. The body keeps the same buffered
	// reader, so any prefetched bytes are preserved and future reads stream.
	c.reader.N = req.responseHeaderLimit() - int64(c.br.Buffered())
	defer func() { c.reader.N = math.MaxInt64 }()
	for {
		resp, err := http.ReadResponse(c.br, &http.Request{Method: req.Method})
		if err != nil {
			if c.reader.N <= 0 {
				return nil, errResponseHeadersTooLarge
			}
			if errors.Is(err, io.EOF) {
				return nil, errConnClosed
			}
			return nil, err
		}
		if resp.StatusCode >= 100 && resp.StatusCode < 200 && resp.StatusCode != http.StatusSwitchingProtocols {
			continue
		}
		return resp, nil
	}
}

func (c *h1Conn) writeRequest(req *Request) error {
	version := "HTTP/1.1"
	if req.Profile.HTTP10 {
		version = "HTTP/1.0"
	}
	w := c.bw
	w.WriteString(req.Method + " " + req.target() + " " + version + "\r\n")
	if _, ok := req.header("Host"); !ok {
		w.WriteString("Host: " + req.URL.Host + "\r\n")
	}
	for _, h := range req.Header {
		w.WriteString(h[0] + ": " + h[1] + "\r\n")
	}
	if _, ok := req.header("Content-Length"); !ok && len(req.Body) > 0 {
		w.WriteString("Content-Length: " + strconv.Itoa(len(req.Body)) + "\r\n")
	}
	w.WriteString("\r\n")
	w.Write(req.Body)
	return w.Flush()
}

func (c *h1Conn) reusable(req *Request, resp *http.Response) bool {
	if req.Profile.HTTP10 || resp.Close || resp.ProtoMinor == 0 {
		return false
	}
	value, _ := req.header("Connection")
	return !strings.EqualFold(value, "close")
}

type h1Body struct {
	conn     *h1Conn
	body     io.ReadCloser
	stop     func() bool
	reusable bool
	once     sync.Once
}

func (b *h1Body) Read(p []byte) (int, error) {
	n, err := b.body.Read(p)
	if errors.Is(err, io.EOF) {
		b.finish(true)
	} else if err != nil {
		b.finish(false)
	}
	return n, err
}

func (b *h1Body) Close() error {
	b.finish(false)
	return nil
}

func (b *h1Body) finish(complete bool) {
	b.once.Do(func() {
		cancelled := !b.stop()
		b.body.Close()
		if complete && b.reusable && !cancelled {
			b.conn.pool.release(b.conn)
		} else {
			b.conn.conn.Close()
		}
	})
}

func flattenHeader(h http.Header) [][2]string {
	names := make([]string, 0, len(h))
	for name := range h {
		names = append(names, name)
	}
	sort.Strings(names)
	var out [][2]string
	for _, name := range names {
		for _, v := range h[name] {
			out = append(out, [2]string{name, v})
		}
	}
	return out
}
