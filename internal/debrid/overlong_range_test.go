package debrid

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

// overlongHost answers each range exactly, but states the whole file's length
// for it and keeps the connection open. cut shortens the body it sends, after
// which it closes. reused counts requests that arrived on a connection that
// had answered one already.
type overlongHost struct {
	data   []byte
	cut    int64
	url    string
	reused atomic.Int32
}

func newOverlongHost(t *testing.T, data []byte, cut int64) *overlongHost {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	h := &overlongHost{data: data, cut: cut, url: "http://" + l.Addr().String() + "/media"}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go h.serve(c)
		}
	}()
	return h
}

func (h *overlongHost) serve(c net.Conn) {
	defer c.Close()
	in := bufio.NewReader(c)
	for n := 0; ; n++ {
		req, err := http.ReadRequest(in)
		if err != nil {
			return
		}
		if n > 0 {
			h.reused.Add(1)
		}
		var first, last int64
		if _, err := fmt.Sscanf(req.Header.Get("Range"), "bytes=%d-%d", &first, &last); err != nil {
			return
		}
		fmt.Fprintf(c, "HTTP/1.1 206 Partial Content\r\nContent-Type: video/mp4\r\nContent-Range: bytes %d-%d/%d\r\nContent-Length: %d\r\n\r\n",
			first, last, len(h.data), len(h.data))
		if _, err := c.Write(h.data[first : last+1-h.cut]); err != nil || h.cut > 0 {
			return
		}
	}
}

func TestRangeWithTheWholeFilesLength(t *testing.T) {
	data := make([]byte, 1<<20)
	for i := range data {
		data[i] = byte(i % 251)
	}
	size := int64(len(data))
	for _, span := range []struct {
		name        string
		first, last int64
	}{{"one byte", 0, 0}, {"middle", 300_000, 399_999}} {
		t.Run(span.name, func(t *testing.T) {
			h := newOverlongHost(t, data, 0)
			e := newFixtureEngine(nil, EngineOptions{HTTPClient: &http.Client{Transport: &http.Transport{}}, HedgeDelay: -1})
			defer e.Close()
			// A read past the range would wait for bytes that never come.
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			conns := make(chan struct{}, 2)
			for range 2 {
				resp, _, err := e.get(ctx, h.url, span.first, span.last, size, false, conns, nil)
				if err != nil {
					t.Fatal(err)
				}
				if err := checkPartialResponse(resp, span.first, span.last, size); err != nil {
					t.Fatal(err)
				}
				got, err := io.ReadAll(resp.Body)
				if err != nil || !bytes.Equal(got, data[span.first:span.last+1]) {
					t.Fatalf("read %d bytes, %v", len(got), err)
				}
				resp.Body.Close()
			}
			if n := h.reused.Load(); n != 0 {
				t.Fatalf("%d requests went out on a connection that still claimed bytes", n)
			}
		})
	}
	t.Run("short body", func(t *testing.T) {
		h := newOverlongHost(t, data, 10)
		e := newFixtureEngine(nil, EngineOptions{HTTPClient: &http.Client{Transport: &http.Transport{}}, HedgeDelay: -1})
		defer e.Close()
		resp, _, err := e.get(t.Context(), h.url, 100, 199, size, false, make(chan struct{}, 2), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if _, err := io.ReadFull(resp.Body, make([]byte, 100)); err != io.ErrUnexpectedEOF {
			t.Fatalf("a cut range read as %v", err)
		}
	})
}

func TestCheckPartialResponseLength(t *testing.T) {
	for _, c := range []struct {
		name   string
		cr     string
		length int64
		ok     bool
	}{
		{"exact", "bytes 100-199/1000", 100, true},
		{"unstated", "bytes 100-199/1000", -1, true},
		{"the whole file's", "bytes 100-199/1000", 1000, true},
		{"shorter", "bytes 100-199/1000", 99, false},
		{"another range", "bytes 0-99/1000", 1000, false},
		{"a shorter range", "bytes 100-150/1000", 1000, false},
		{"another file", "bytes 100-199/2000", 1000, false},
		{"no range", "", 1000, false},
	} {
		resp := &http.Response{StatusCode: http.StatusPartialContent, Header: http.Header{}, ContentLength: c.length}
		if c.cr != "" {
			resp.Header.Set("Content-Range", c.cr)
		}
		if err := checkPartialResponse(resp, 100, 199, 1000); (err == nil) != c.ok {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}
