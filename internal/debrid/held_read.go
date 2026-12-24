package debrid

import (
	"context"
	"io"

	"github.com/braedonsaunders/ether/internal/core"
)

// heldBlockLocked returns a block that is whole in memory, not one that is
// still on its way.
func (f *remoteFile) heldBlockLocked(idx int64) []byte {
	if data := f.edges[idx]; data != nil {
		return data
	}
	if data, ok := f.mem.Peek(idx); ok {
		return data
	}
	if data := f.cacheBlock(idx); data != nil {
		return data
	}
	return f.historyBlock(idx)
}

func (f *remoteFile) heldInMemoryLocked(idx int64) bool {
	return f.edges[idx] != nil || f.mem.Contains(idx) || f.e.memoryCache.Has(f.memoryKey(idx)) || f.historyBlock(idx) != nil
}

// heldOnDisk asks the index of the local disk cache for a block it has
// checked, not a cache that other servers share.
func (f *remoteFile) heldOnDisk(idx int64) bool {
	index, ok := f.e.cache.(interface{ HasIndexedSegment(string, int) bool })
	return ok && index.HasIndexedSegment(f.id, int(idx))
}

// HeldFrom implements core.HeldReaderAt from the indexes of memory and disk.
func (s *httpSource) HeldFrom(off, limit int64) int64 {
	f := s.f
	if off < 0 || off >= f.size || limit <= 0 {
		return 0
	}
	end := off + min(limit, f.size-off)
	at := off
	for at < end {
		idx := at / f.e.block
		f.bmu.Lock()
		have := f.heldInMemoryLocked(idx)
		f.bmu.Unlock()
		if !have && !f.heldOnDisk(idx) {
			break
		}
		at = min(end, (idx+1)*f.e.block)
	}
	return at - off
}

// ReadHeldAtContext implements core.HeldReaderAt. It has no way to the
// debrid service: a block that is gone by now ends the read.
func (s *httpSource) ReadHeldAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	f := s.f
	if off < 0 || off >= f.size {
		return 0, io.EOF
	}
	n := 0
	for n < len(p) {
		at := off + int64(n)
		if at >= f.size {
			return n, io.EOF
		}
		if err := ctx.Err(); err != nil {
			return n, err
		}
		idx := at / f.e.block
		f.bmu.Lock()
		data := f.heldBlockLocked(idx)
		f.bmu.Unlock()
		if data == nil && f.heldOnDisk(idx) {
			data, _ = f.diskGet(ctx, idx)
		}
		skip := at - idx*f.e.block
		if int64(len(data)) <= skip {
			return n, core.ErrNotAvailable
		}
		n += copy(p[n:], data[skip:])
	}
	return n, nil
}
