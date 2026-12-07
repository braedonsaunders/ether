package plex

import (
	"compress/gzip"
	"io"
	"sync"
)

// gzipWriters holds gzip writers for reuse across responses. A new writer
// allocates and zeroes its compressor on the first Write (about 1.1 MB of
// hash tables, window and token buffer at the default level), which costs
// more than compressing a typical response body. A reset writer reuses that memory. The level is
// unchanged, so the compressed bytes are the same as a new writer's.
var gzipWriters sync.Pool

// pooledGzip is a writer and the sink it writes to. Pointing the sink at each
// response's writer, and clearing it after, lets a pooled writer keep no
// response alive without a second Reset.
type pooledGzip struct {
	zw   *gzip.Writer
	sink gzipSink
}

type gzipSink struct{ w io.Writer }

func (s *gzipSink) Write(p []byte) (int, error) { return s.w.Write(p) }

func newPooledGzip() *pooledGzip {
	p := &pooledGzip{}
	p.zw = gzip.NewWriter(&p.sink)
	return p
}

// write writes body to w as one gzip stream. Reset starts a fresh stream
// (header, checksum, dictionary and any error from an earlier response).
func (p *pooledGzip) write(w io.Writer, body []byte) error {
	p.zw.Reset(&p.sink)
	p.sink.w = w
	_, err := p.zw.Write(body)
	if cerr := p.zw.Close(); err == nil {
		err = cerr
	}
	p.sink.w = nil
	return err
}

// writeGzip writes body to w as a gzip stream at the default level.
func writeGzip(w io.Writer, body []byte) error {
	p, _ := gzipWriters.Get().(*pooledGzip)
	if p == nil {
		p = newPooledGzip()
	}
	err := p.write(w, body)
	if err == nil {
		// A failed writer keeps its error, which can be the destination
		// itself; let it go instead of keeping it in the pool.
		gzipWriters.Put(p)
	}
	return err
}
