package segcache

import "path/filepath"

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
