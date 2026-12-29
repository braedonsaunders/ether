package segcache

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	previewPercent   = 2
	previewFilmLimit = 400 << 20
	// maxPreviewWriters pictures at most are on their way to the disk at once.
	maxPreviewWriters = 2
	// defaultPreviewMargin stays free beside the pictures under way when one begins:
	// a piece for each of the maxWriters places, most below 1 MiB.
	defaultPreviewMargin = maxWriters << 20
)

type previewKey struct {
	id  string
	tag [8]byte
}

type previewFilm struct {
	key    previewKey
	pieces lruList
	bytes  int64
}

func (c *Cache) previewExcessLocked() int64 {
	used := c.previewUsed.Load()
	if used == 0 {
		return 0
	}
	return used - scalePercent(c.usageLimitLocked(c.floorCapSnap, c.floorOKSnap), previewPercent)
}

func (c *Cache) blocked(id string) bool {
	c.mu.Lock()
	check := c.blockCheck
	c.mu.Unlock()
	return check != nil && check(id)
}

// A preview publishes by linking its finished temporary file. Link never
// overwrites a play's file. Removing the source cancels a pending link.
type previewWrite struct {
	key     previewKey
	seg     int
	size    int64 // 0 once it is entered
	rel     *release
	files   FilePool // of its first check
	gone    bool     // its release was removed or the cache closed
	written bool     // a fresh free-space reading already excludes it
	source  string   // only while publication is possible
}

// PreviewRoom goes by the last measurement. It reserves no bytes.
func (c *Cache) PreviewRoom(id string, tag [8]byte, size int64) error {
	if id == "" || c.blocked(id) {
		return core.ErrPreviewFull
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	p := &previewWrite{key: previewKey{id, tag}, size: size}
	if err := c.previewOpenLocked(p); err != nil {
		return err
	}
	if err := c.previewRoomLocked(p, c.previewMargin); err != nil {
		return err
	}
	if len(c.previewWrites) == maxPreviewWriters {
		return core.ErrPreviewBusy
	}
	return nil
}

// previewRoomLocked looks for room for p beside the pictures under way, if its film is
// being played. What can't fit whatever goes is refused for good, the rest for now.
func (c *Cache) previewRoomLocked(p *previewWrite, margin int64) error {
	film, pending, held := p.size, p.size, int64(0)
	for _, q := range c.previewWrites {
		if q == p {
			continue
		}
		pending += q.size
		if q.key == p.key {
			film += q.size
		}
	}
	for key, f := range c.previews {
		if key == p.key {
			film += f.bytes
		}
		// The sweeps take all others first, so those are in nobody's way.
		if _, live := c.pins[key.id][livePlaybackPin]; live || c.previewPinnedLocked(key.id) {
			held += f.bytes
		}
	}
	limit := c.usageLimitLocked(c.floorCapSnap, c.floorOKSnap)
	share := scalePercent(limit, previewPercent)
	if p.size <= 0 || limit > 0 && p.size > share || film > previewFilmLimit {
		return core.ErrPreviewFull
	}
	// While an admission works out its room (poolUsage), it may have counted already.
	_, live := c.pins[p.key.id][livePlaybackPin]
	// Only a play makes the folder of a release.
	r := c.rels[p.key.id]
	if !live || r == nil || !r.metaOK || c.poolUsage.Load() != nil || held+pending > share || pending+margin > c.roomForLocked(limit, c.used) {
		return core.ErrPreviewBusy
	}
	return nil
}

// previewOpenLocked refuses a picture that the cache doesn't take, or no longer.
func (c *Cache) previewOpenLocked(p *previewWrite) error {
	if c.closed || c.shared != nil || c.policy.Mode == "off" {
		return core.ErrPreviewFull
	}
	if p.gone || c.previewBars[p.key.id] > 0 {
		return core.ErrPreviewBusy
	}
	return nil
}

// Check before writing and on both sides of publication.
func (c *Cache) checkPreviewLocked(p *previewWrite, margin int64) error {
	if err := c.previewOpenLocked(p); err != nil {
		return err
	}
	r := c.rels[p.key.id]
	if r != nil && r.segs[p.seg] != nil {
		return core.ErrPreviewTaken
	}
	if err := c.previewRoomLocked(p, margin); err != nil {
		return err
	}
	if r.deleting[p.seg] > 0 || c.files != p.files {
		return core.ErrPreviewBusy
	}
	return nil
}

// PutPreviewParts writes the same bytes as PutParts.
func (c *Cache) PutPreviewParts(ctx context.Context, id string, seg int, tag [8]byte, head, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validKey(id, seg); err != nil {
		return err
	}
	if c.blocked(id) {
		return core.ErrPreviewFull
	}
	p := &previewWrite{key: previewKey{id, tag}, seg: seg, size: int64(len(head)) + int64(len(data))}
	if err := c.beginPreview(p); err != nil {
		return err
	}
	defer c.endPreview(p)
	tmp, err := c.writeTemp(p.rel.dir, seg, head, data)
	if err != nil {
		return err
	}
	c.mu.Lock()
	p.written = true
	c.mu.Unlock()
	if err := ctx.Err(); err != nil {
		c.removePreviewTemp(p, tmp)
		return err
	}
	return c.placePreview(p, tmp)
}

func (c *Cache) removePreviewTemp(p *previewWrite, tmp string) {
	c.mu.Lock()
	p.written = false
	c.mu.Unlock()
	os.Remove(tmp)
}

func (c *Cache) beginPreview(p *previewWrite) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	p.files = c.files
	if err := c.checkPreviewLocked(p, c.previewMargin); err != nil {
		return err
	}
	if len(c.previewWrites) == maxPreviewWriters {
		return core.ErrPreviewBusy
	}
	for _, q := range c.previewWrites {
		if q.key.id == p.key.id && q.seg == p.seg {
			return core.ErrPreviewBusy
		}
	}
	p.rel = c.rels[p.key.id]
	p.rel.users++
	c.temps.refs.Add(1)
	c.previewWrites = append(c.previewWrites, p)
	c.previewPending += p.size
	return nil
}

func (c *Cache) endPreview(p *previewWrite) {
	defer c.temps.release()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.previewWrites = slices.DeleteFunc(c.previewWrites, func(q *previewWrite) bool { return q == p })
	c.previewPending -= p.size
	c.releaseUseLocked(p.rel)
}

// Credit only files present throughout the disk measurement. Cancellation
// clears written before unlink, so newly freed space is never counted twice.
type previewSample [maxPreviewWriters]*previewWrite

func (c *Cache) writtenPreviewsLocked() (sample previewSample) {
	for i, p := range c.previewWrites {
		if p.written {
			sample[i] = p
		}
	}
	return sample
}

func (c *Cache) stillWritten(sample previewSample) (bytes int64) {
	if sample == (previewSample{}) {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, p := range sample {
		if p != nil && p.written {
			bytes += p.size
		}
	}
	return bytes
}

// A play can replace a linked picture even before we take the piece lock
// again. In that case its index entry and file both belong to the play.
func (c *Cache) placePreview(p *previewWrite, tmp string) error {
	defer c.removePreviewTemp(p, tmp)
	id := p.key.id
	c.mu.Lock()
	err := c.previewOpenLocked(p)
	c.mu.Unlock()
	if err != nil {
		return err
	}
	if c.blocked(id) {
		return core.ErrPreviewFull
	}
	path := filepath.Join(p.rel.dir, segName(p.seg))
	st := c.segmentLock(id, p.seg)
	if !st.TryLock() {
		return core.ErrPreviewBusy
	}
	c.mu.Lock()
	_, stuck := c.stuck[stuckFile{id, p.seg}]
	generation := p.rel.unlinkGeneration
	err = c.checkPreviewLocked(p, 0)
	if err == nil {
		p.source = tmp
	}
	if err == nil && stuck {
		// Link cannot replace the unindexed file. Retry its failed unlink.
		err = c.discardPicture(st, p, path, true)
		c.mu.Lock()
		generation = p.rel.unlinkGeneration
	}
	c.mu.Unlock()
	st.Unlock()
	if err != nil {
		return err
	}

	if c.beforeRename != nil {
		c.beforeRename(id)
	}
	started := time.Now()
	err = os.Link(tmp, path)
	c.noteDisk(diskRename, started)

	st = c.segmentLock(id, p.seg)
	st.Lock()
	wake := false
	defer func() {
		st.Unlock()
		if wake {
			c.signalEvict()
		}
	}()
	c.mu.Lock()
	p.source = ""
	if c.closed || p.gone {
		stopped := c.previewOpenLocked(p)
		// Removing the source may have failed. A link that landed after
		// the directory scan is ours unless playback took the piece.
		if !c.closed && err == nil && p.rel.segs[p.seg] == nil {
			return errors.Join(stopped, c.discardPicture(st, p, path, false))
		}
		c.mu.Unlock()
		return stopped
	}
	if p.rel.segs[p.seg] != nil {
		c.mu.Unlock()
		return core.ErrPreviewTaken
	}
	if err != nil {
		c.mu.Unlock()
		return err
	}
	// A play could have filled the pool, or replaced and evicted this
	// piece. Check against the same snapshot in which we enter it.
	err = c.checkPreviewLocked(p, 0)
	if err == nil && generation != p.rel.unlinkGeneration {
		err = core.ErrPreviewBusy
	}
	if err != nil {
		return errors.Join(err, c.discardPicture(st, p, path, false))
	}
	now := c.now().UnixNano()
	c.markPreviewLocked(c.indexEntryLocked(p.rel, p.seg, p.size, now), p.key)
	c.previewPending -= p.size
	p.size = 0
	wake = c.shouldWakeEvictLocked(now)
	c.mu.Unlock()
	return nil
}

// discardPicture consumes mu and returns with the piece locked.
// Keep the key registered, but let playback pass during the unlink.
// The deleting count also keeps a directory scan from adopting the file.
func (c *Cache) discardPicture(st keyLock[segmentKey], p *previewWrite, path string, retry bool) error {
	// Remove may have claimed this link or already charged its failed unlink.
	if _, stuck := c.stuck[stuckFile{p.rel.id, p.seg}]; p.rel.deleting[p.seg] > 0 || stuck && !retry {
		c.mu.Unlock()
		return nil
	}
	// Register under mu before Close can hand this path to a new cache.
	c.previewUnlinks.Add(1)
	defer c.previewUnlinks.Done()
	r := p.rel
	if r.deleting == nil {
		r.deleting = make(map[int]int)
	}
	r.deleting[p.seg]++
	hook := c.beforeUnlink
	c.mu.Unlock()
	st.lock.discarding = true
	st.lock.Unlock()
	if hook != nil {
		hook()
	}
	err := os.Remove(path)
	st.lock.Lock()
	st.lock.discarding = false
	c.mu.Lock()
	defer c.mu.Unlock()
	if err == nil || errors.Is(err, os.ErrNotExist) {
		c.finishDeletingLocked(r, p.seg)
		c.unstickLocked(r.id, p.seg)
		c.publishRoomLocked()
		return nil
	}
	if retry {
		c.finishDeletingLocked(r, p.seg) // the previous failure is still charged
	} else {
		c.roomUnlinkBytes += p.size
		c.finishDroppedLocked(&entry{rel: r, seg: p.seg, size: p.size}, false)
	}
	return err
}

// barPreviews prevents another picture from starting during removal.
func (c *Cache) barPreviews(id string) (done func()) {
	c.mu.Lock()
	if c.previewBars == nil {
		c.previewBars = make(map[string]int)
	}
	c.previewBars[id]++
	sources := c.cancelPreviewsLocked(id)
	c.mu.Unlock()
	removeSources(sources)
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.previewBars[id]--; c.previewBars[id] == 0 {
			delete(c.previewBars, id)
		}
	}
}

// Revoke the source names before walking a release or handing the cache
// to its next owner. A link that succeeded first is already visible there.
func (c *Cache) cancelPreviewsLocked(id string) (sources []string) {
	for _, p := range c.previewWrites {
		if id == "" || p.key.id == id {
			p.gone = true
			p.written = false
			if p.source != "" {
				sources = append(sources, p.source)
			}
		}
	}
	return sources
}

func removeSources(sources []string) {
	for _, path := range sources {
		_ = os.Remove(path)
	}
}

func (c *Cache) markPreviewLocked(e *entry, key previewKey) {
	if c.previews == nil {
		c.previews = make(map[previewKey]*previewFilm)
	}
	f := c.previews[key]
	if f == nil {
		f = &previewFilm{key: key}
		c.previews[key] = f
	}
	if e.rel.previews == nil {
		e.rel.previews = make(map[int]*previewFilm)
	}
	e.rel.previews[e.seg] = f
	e.preview = true
	f.pieces.pushFront(e)
	f.bytes += e.size
	e.rel.previewBytes += e.size
	c.previewUsed.Add(e.size)
	c.publishRoomLocked()
}

func (c *Cache) unmarkPreviewLocked(e *entry) {
	r := e.rel
	f := r.previews[e.seg]
	f.pieces.remove(e)
	f.bytes -= e.size
	r.previewBytes -= e.size
	c.previewUsed.Add(-e.size)
	e.preview = false
	delete(r.previews, e.seg)
	if r.previewBytes == 0 {
		r.previews = nil
	}
	if f.bytes == 0 {
		delete(c.previews, f.key)
	}
}

// PromotePreview records successful playback of the matching file.
func (c *Cache) PromotePreview(id string, seg int, tag [8]byte) bool {
	if c.previewUsed.Load() == 0 {
		return false
	}
	st := c.segmentLock(id, seg)
	st.RLock()
	defer st.RUnlock()
	c.mu.Lock()
	r := c.rels[id]
	if c.closed || r == nil || r.previews[seg] == nil || r.previews[seg].key.tag != tag {
		c.mu.Unlock()
		return false
	}
	e := r.segs[seg]
	now := c.now()
	c.unmarkPreviewLocked(e)
	c.publishRoomLocked()
	c.useEntryLocked(e, now.UnixNano())
	e.touched = now.UnixNano()
	c.mu.Unlock()
	path := filepath.Join(r.dir, segName(seg))
	if err := os.Chtimes(path, now, now); err != nil && !errors.Is(err, os.ErrNotExist) {
		c.logger.Debug("touch segment", "path", path, "err", err)
	}
	return true
}

func (c *Cache) previewPinnedLocked(id string) bool {
	for reason := range c.pins[id] {
		if !transient(reason) {
			return true
		}
	}
	return false
}

// Within a film, later fetches usually lie farther ahead.
func (c *Cache) dropPreviewsLocked(need int64, playing bool, victims []*entry) []*entry {
	if need <= 0 || c.previewUsed.Load() == 0 {
		return victims
	}
	for key, f := range c.previews {
		_, live := c.pins[key.id][livePlaybackPin]
		if live != playing || c.previewPinnedLocked(key.id) {
			continue
		}
		for f.pieces.head != nil {
			e := f.pieces.head
			need -= e.size
			c.metrics.EvictedBytes += e.size
			c.dropLocked(e)
			victims = append(victims, e)
			if need <= 0 {
				return victims
			}
		}
	}
	return victims
}
