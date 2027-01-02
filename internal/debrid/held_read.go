package debrid

import (
	"bytes"
	"context"
	"io"

	"github.com/braedonsaunders/ether/internal/core"
)

// heldBlockLocked returns a block that is whole in memory, also while it waits
// for the disk, not one that is still on its way here. It is memGetLocked
// without a trace.
func (f *remoteFile) heldBlockLocked(idx int64) []byte {
	if w := f.writing[idx]; w != nil {
		return w.data
	}
	if data := f.edges[idx]; data != nil {
		return data
	}
	if data, ok := f.mem.Peek(idx); ok {
		return data
	}
	if f.text != nil {
		if data, ok := f.text.Peek(idx); ok {
			return data
		}
	}
	if data, ok := f.e.memoryCache.Peek(f.memoryKey(idx)).([]byte); ok {
		return data
	}
	return f.historyBlock(idx)
}

// heldOnDisk reads a block that the local disk cache lists as checked.
func (f *remoteFile) heldOnDisk(idx int64) []byte {
	cache, ok := f.e.cache.(core.HeldSegments)
	if !ok {
		return nil
	}
	raw, ok := cache.ReadIndexedSegment(f.id, f.segment(idx))
	if !ok || int64(len(raw)) != 8+f.blockLen(idx) || !bytes.Equal(raw[:8], f.tag[:]) {
		return nil
	}
	return raw[8:]
}

// HeldParts implements core.HeldReaderAt.
func (s *httpSource) HeldParts() int {
	f := s.f
	f.bmu.Lock()
	parts := f.mem.Len() + len(f.edges) + len(f.writing)
	if f.text != nil {
		parts += f.text.Len()
	}
	f.bmu.Unlock()
	if cache, ok := f.e.cache.(core.HeldSegments); ok {
		parts += cache.IndexedSegments(f.id)
	}
	return parts
}

// HeldFrom implements core.HeldReaderAt from the indexes of memory and disk.
func (s *httpSource) HeldFrom(off, limit int64) int64 {
	f := s.f
	if off < 0 || off >= f.size || limit <= 0 {
		return 0
	}
	end := off + min(limit, f.size-off)
	disk, _ := f.e.cache.(core.HeldSegments)
	at := off
	for at < end {
		idx := at / f.e.block
		f.bmu.Lock()
		have := f.heldBlockLocked(idx) != nil
		f.bmu.Unlock()
		if !have && (disk == nil || !disk.HasIndexedSegment(f.id, f.segment(idx))) {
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
		if data == nil {
			data = f.heldOnDisk(idx)
		}
		skip := at - idx*f.e.block
		if int64(len(data)) <= skip {
			return n, core.ErrNotAvailable
		}
		n += copy(p[n:], data[skip:])
	}
	return n, nil
}

// PreviewService groups accounts by service, just as the connection budget does.
func (s *httpSource) PreviewService() string {
	p, _ := s.f.payload()
	if account := s.f.e.svc.previewAccount(p); account != nil {
		return configuredMediaRoute(account.config()).key
	}
	return ""
}

// PreviewReserve accepts a complete piece of this file regardless of
// which reader or preview put it here.
func (s *httpSource) PreviewReserve(from, end int64) bool {
	f := s.f
	if from < 0 || end <= from || end > f.size {
		return false
	}
	disk, _ := f.e.cache.(interface {
		HasTaggedSegment(string, int, [8]byte, int64) bool
	})
	for i := from / f.e.block; i <= (end-1)/f.e.block; i++ {
		f.bmu.Lock()
		have := f.heldBlockLocked(i) != nil
		f.bmu.Unlock()
		if !have && (disk == nil || !disk.HasTaggedSegment(f.id, f.segment(i), f.tag, int64(len(f.tag))+f.blockLen(i))) {
			return false
		}
	}
	return true
}
