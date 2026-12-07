package stream

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

// ReadViewsAtContext implements core.ViewReaderAt: it reads like
// ReadAtContext, but lends the bytes of decoded segments as read-only views
// instead of copying them into p (a concealed gap is lent as zeros). Plans
// that rewrite bytes (multi-clip Blu-ray features, encrypted members, disc
// image features) are read into p as before, with no views.
//
// A view stays valid and unchanged for as long as the caller holds it:
// segment bytes are allocated per segment (the decoded article, the disk
// cache's file read, a repair's output), never written once the segment is
// published, and never reused; eviction from the hot buffer or the RAM cache
// only drops their reference, so the garbage collector keeps viewed bytes
// alive while a view holds them. Pooling segment buffers would break this:
// views would first need reference counts.
func (s *source) ReadViewsAtContext(ctx context.Context, p []byte, off int64) (int, [][]byte, error) {
	if !s.lendsViews() {
		n, err := s.readAt(ctx, p, off, true)
		return n, nil, err
	}
	sink := &viewSink{}
	n, err := s.readAtOpts(ctx, p, off, true, 0, core.PriorityLive, nil, sink)
	if sink.spoiled || sink.n != n {
		// A layer wrote p instead of lending; read again by copying.
		n, err = s.readAt(ctx, p, off, true)
		return n, nil, err
	}
	if n == 0 {
		return 0, nil, err
	}
	return n, sink.views, err
}

// lendsViews reports whether reads of this plan can be served as views.
func (s *source) lendsViews() bool {
	return len(s.plan.spans) == 0 && len(s.plan.sub) == 0 && s.plan.encrypted == nil
}

// viewSink collects the views one read lends instead of copying. Positions
// count from the start of that read, as in its buffer.
type viewSink struct {
	views   [][]byte
	n       int
	spoiled bool // a layer had to place bytes in the buffer; the caller copies instead
}

// zeroPage backs the views of concealed gaps. Views are read-only.
var zeroPage [64 << 10]byte

func (v *viewSink) add(b []byte) {
	if len(b) > 0 {
		v.views = append(v.views, b[:len(b):len(b)])
		v.n += len(b)
	}
}

// zeros lends n zero bytes.
func (v *viewSink) zeros(n int) {
	v.views = appendZeros(v.views, n)
	v.n += n
}

// zero replaces the lent bytes [from, to) with zeros.
func (v *viewSink) zero(from, to int) {
	if from >= to {
		return
	}
	out := make([][]byte, 0, len(v.views)+2)
	pos := 0
	for _, b := range v.views {
		lo, hi := pos, pos+len(b)
		pos = hi
		if hi <= from || lo >= to {
			out = append(out, b)
			continue
		}
		if lo < from {
			out = append(out, b[:from-lo:from-lo])
		}
		out = appendZeros(out, min(hi, to)-max(lo, from))
		if hi > to {
			out = append(out, b[to-lo:])
		}
	}
	v.views = out
}

func (v *viewSink) spoil() { v.spoiled = true }

func appendZeros(views [][]byte, n int) [][]byte {
	for n > 0 {
		k := min(n, len(zeroPage))
		views = append(views, zeroPage[:k:k])
		n -= k
	}
	return views
}
