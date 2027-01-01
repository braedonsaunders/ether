package segcache

import (
	"errors"
	"path/filepath"

	"github.com/braedonsaunders/ether/internal/core"
)

// localIndex is the cache whose index is in this server's memory, or nil.
func (c *Cache) localIndex() *Cache {
	if c.shared != nil {
		return c.shared.localFallback()
	}
	return c
}

// ReadIndexedSegment returns a segment for which HasIndexedSegment says yes.
// Unlike Get it does not count as use: order, times and counters stay, so
// reading for something nobody has asked for keeps nothing here longer. It
// asks no shared cache, and leaves a damaged file to the next Get.
func (c *Cache) ReadIndexedSegment(releaseID string, segment int) ([]byte, bool) {
	if c = c.localIndex(); c == nil {
		return nil, false
	}
	c.mu.Lock()
	var e *entry
	r := c.rels[releaseID]
	if r != nil && !c.closed && !c.passThrough {
		e = r.segs[segment]
	}
	if e == nil || e.unverified {
		c.mu.Unlock()
		return nil, false
	}
	path, size := filepath.Join(r.dir, segName(segment)), e.size
	c.mu.Unlock()
	// The reader owns its descriptor, and readSegment verifies the complete
	// record. A speculative disk read must not queue a writer ahead of Play.
	data, err := readSegment(path, size)
	c.mu.Lock()
	current := !c.closed && c.rels[releaseID] == r && r.segs[segment] == e
	c.mu.Unlock()
	return data, err == nil && current
}

// IndexedSegments counts the segments of a release in the local index.
func (c *Cache) IndexedSegments(releaseID string) int {
	if c = c.localIndex(); c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if r := c.rels[releaseID]; r != nil {
		return len(r.segs)
	}
	return 0
}

// HasTaggedSegment checks the in-memory index. After a restart only
// a verified read can recover the tag from the stored prefix.
func (c *Cache) HasTaggedSegment(id string, seg int, tag [8]byte, size int64) bool {
	if c = c.localIndex(); c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if r := c.rels[id]; r != nil && !c.closed && !c.passThrough {
		e := r.segs[seg]
		return e != nil && !e.unverified && e.tagged && e.tag == tag && e.size == size
	}
	return false
}

// CheckPreviewSegment lets a fill use an earlier play's pieces after a
// restart. Absence is fine. A different file or a damaged piece occupies
// the slot and cannot be replaced by a preview.
func (c *Cache) CheckPreviewSegment(id string, seg int, tag [8]byte, size int64) error {
	return c.checkPreviewSegment(id, seg, tag, size, readSegment)
}

func (c *Cache) checkPreviewSegment(id string, seg int, tag [8]byte, size int64, read func(string, int64) ([]byte, error)) error {
	if c = c.localIndex(); c == nil {
		return core.ErrPreviewFull
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.passThrough {
		return core.ErrPreviewFull
	}
	r := c.rels[id]
	if r == nil || r.segs[seg] == nil {
		return nil
	}
	e := r.segs[seg]
	if e.size != size || size < int64(len(tag)) {
		return errors.ErrUnsupported
	}
	if e.unverified || !e.tagged {
		if _, err := c.verifyLocked(r, e, read); err != nil {
			return err
		}
	}
	if e.tag != tag {
		return errors.ErrUnsupported
	}
	return nil
}

// ReadPreviewSegment returns the checked record in a place, for a fill whose
// records say themselves what they hold. Without one it returns nothing and no
// error. The other errors are those of CheckPreviewSegment, but a disk that fails to read
// says nothing about the record: ErrPreviewBusy.
func (c *Cache) ReadPreviewSegment(id string, seg int) ([]byte, error) {
	if c = c.localIndex(); c == nil {
		return nil, core.ErrPreviewFull
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.passThrough {
		return nil, core.ErrPreviewFull
	}
	r := c.rels[id]
	if r == nil || r.segs[seg] == nil {
		return nil, nil
	}
	failed := false
	data, err := c.verifyLocked(r, r.segs[seg], func(path string, size int64) ([]byte, error) {
		data, err := readSegment(path, size)
		failed = err != nil && !errors.Is(err, errCorrupt)
		return data, err
	})
	if failed {
		return nil, core.ErrPreviewBusy
	}
	return data, err
}

// verifyLocked reads a piece and vouches for it from then on. As in
// ReadIndexedSegment, hold neither the segment lock nor the index during the
// read. A replacement, which can reuse the entry, invalidates even a failed
// read. Leave the new piece for the next look.
func (c *Cache) verifyLocked(r *release, e *entry, read func(string, int64) ([]byte, error)) ([]byte, error) {
	seg, size, touched := e.seg, e.size, e.touched
	path := filepath.Join(r.dir, segName(seg))
	c.mu.Unlock()
	data, err := read(path, size)
	c.mu.Lock()
	if c.closed || c.passThrough || c.rels[r.id] != r || r.segs[seg] != e || e.touched != touched || e.size != size {
		return nil, core.ErrPreviewBusy
	}
	if err != nil || len(data) < len(e.tag) {
		return nil, errors.ErrUnsupported
	}
	e.tag, e.tagged, e.unverified = [8]byte(data), true, false
	return data, nil
}
