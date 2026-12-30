package stream

import (
	"context"
	"io"

	"github.com/braedonsaunders/ether/internal/core"
)

// heldSlot is a listed or grown part of a posted file and the bytes of the
// video that it gives.
type heldSlot struct {
	file       *postedFile
	slot       int
	begin, end int64 // in the posted file
	bufOff     int64 // of begin, from the start of the range, or of its encrypted bytes
}

// heldSlots walks the parts of [off, off+n) as long as their articles are in
// the local disk cache and checked. It says no where a read would first have
// to look at the archive: unchecked volumes, discs and archives in an encrypted
// archive, clips joined in one timeline. Nothing counts as here while playback
// leaves a slow disk alone. walk returns whether to go on. The pieces are a
// preview's or, for a play, only what that would read without a look at a volume.
func (s *source) heldSlots(off, n int64, play bool, walk func(heldSlot) bool) {
	cache, ok := s.e.cache.(core.HeldSegments)
	if !ok || s.releaseID == "" || s.ctx.Err() != nil || off < 0 || off >= s.plan.size || n <= 0 || !s.plan.ofArticles() {
		return
	}
	end := off + min(n, s.plan.size-off)
	var pieces []piece
	if play {
		pieces = s.plan.heldPieces(off, end)
	} else {
		pieces, _, _ = s.plan.previewPieces(off, end)
	}
	for _, pc := range pieces {
		file := s.plan.vols[pc.vol]
		next, stop := pc.off, pc.off+pc.n
		for _, slot := range file.slotsFor(pc.off, pc.n) {
			begin, until, exact := file.rangeOf(slot)
			if !exact || begin > next || until <= next || s.e.disk.unused() || !cache.HasIndexedSegment(s.releaseID, file.cacheSlot(slot)) {
				return
			}
			until = min(until, stop)
			if !walk(heldSlot{file: file, slot: slot, begin: next, end: until, bufOff: pc.bufOff + next - pc.off}) {
				return
			}
			if next = until; next == stop {
				break
			}
		}
		if next < stop {
			return
		}
	}
}

// HeldFrom implements core.HeldReaderAt from the index of the disk cache.
func (s *source) HeldFrom(off, limit int64) int64 { return s.heldFrom(off, limit, false) }

func (s *source) heldFrom(off, limit int64, play bool) (n int64) {
	s.heldSlots(off, limit, play, func(h heldSlot) bool {
		n = h.bufOff + h.end - h.begin
		return true
	})
	if n == 0 {
		return 0
	}
	return min(s.plan.decrypted(off, n), limit, s.plan.size-off)
}

// HeldParts implements core.HeldReaderAt. It changes when the disk begins to
// rest and when that ends, so whoever looks again only then does.
func (s *source) HeldParts() int {
	if cache, ok := s.e.cache.(core.HeldSegments); ok && !s.e.disk.unused() {
		return cache.IndexedSegments(s.releaseID)
	}
	return 0
}

// ReadHeldAtContext implements core.HeldReaderAt. It has no way to a Usenet
// server: an article that is gone by now ends the read.
func (s *source) ReadHeldAtContext(ctx context.Context, p []byte, off int64) (n int, err error) {
	if off >= s.plan.size {
		return 0, io.EOF
	}
	cache, ok := s.e.cache.(core.HeldSegments)
	if !ok || s.e.disk.unused() {
		return 0, core.ErrNotAvailable
	}
	done, err := s.e.diskTurns.take(ctx, diskOther) // the player's reads go first
	if err != nil {
		return 0, err
	}
	defer done()
	if s.plan.encrypted != nil {
		return s.decryptHeld(ctx, cache, p, off)
	}
	s.heldSlots(off, int64(len(p)), false, func(h heldSlot) bool {
		if ctx.Err() != nil {
			return false
		}
		seg, ok := s.heldSegment(cache, h.file, h.slot)
		if !ok || h.begin < seg.begin || h.end > seg.end() {
			return false
		}
		n += copy(p[h.bufOff:], seg.data[h.begin-seg.begin:h.end-seg.begin])
		return true
	})
	switch {
	case ctx.Err() != nil:
		return n, ctx.Err()
	case n == len(p):
		return n, nil
	case off+int64(n) == s.plan.size:
		return n, io.EOF
	}
	return n, core.ErrNotAvailable
}

// decodeHeldSegment is decodeCachedSegment for a picture. A record that names its article
// has to name one of the slot's. Repaired and old records name none.
func decodeHeldSegment(get func(slot int) ([]byte, bool), pf *postedFile, slot int) (*segData, bool) {
	seg, ok := decodeCachedSegment(get, pf.cacheSlot(slot), pf, slot)
	return seg, ok && (seg.article == 0 || pf.listsArticle(slot, seg.article))
}

func (s *source) heldSegment(cache core.HeldSegments, pf *postedFile, slot int) (*segData, bool) {
	return decodeHeldSegment(func(slot int) ([]byte, bool) {
		return cache.ReadIndexedSegment(s.releaseID, slot)
	}, pf, slot)
}

// decryptHeld is ReadHeldAtContext for an encrypted video. The disk has the articles as
// they were posted, and what is decrypted here goes to the caller alone.
func (s *source) decryptHeld(ctx context.Context, cache core.HeldSegments, p []byte, off int64) (n int, err error) {
	here := s.HeldFrom(off, int64(len(p)))
	if here > 0 {
		held := &heldArticles{ctx: ctx, s: s, cache: cache}
		var r io.ReaderAt
		if r, err = s.plan.decrypter(func(pf *postedFile) io.ReaderAt { return heldVolume{held, pf} }); err == nil {
			n, err = r.ReadAt(p[:here], off)
		}
	}
	switch {
	case ctx.Err() != nil:
		return n, ctx.Err()
	case err != nil: // ErrNotAvailable where an article has gone meanwhile
		return n, err
	case n == len(p):
		return n, nil
	case off+int64(n) == s.plan.size:
		return n, io.EOF
	}
	return n, core.ErrNotAvailable
}

// heldArticles reads articles from the disk cache, for one reader. It keeps the last
// one: a decrypter asks for small parts in turn.
type heldArticles struct {
	ctx   context.Context
	s     *source
	cache core.HeldSegments
	file  *postedFile
	seg   *segData
}

// heldVolume is a posted file as far as its articles are held.
type heldVolume struct {
	*heldArticles
	pf *postedFile
}

func (v heldVolume) ReadAt(p []byte, off int64) (n int, err error) {
	for n < len(p) {
		if err := v.ctx.Err(); err != nil {
			return n, err
		}
		at := off + int64(n)
		if v.file != v.pf || at < v.seg.begin || at >= v.seg.end() {
			if v.s.e.disk.unused() {
				return n, core.ErrNotAvailable
			}
			seg, ok := v.s.heldSegment(v.cache, v.pf, v.pf.locate(at))
			if !ok || at < seg.begin || at >= seg.end() {
				return n, core.ErrNotAvailable
			}
			v.file, v.seg = v.pf, seg
		}
		n += copy(p[n:], v.seg.data[at-v.seg.begin:])
	}
	return n, nil
}
