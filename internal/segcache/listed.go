package segcache

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// Asking the disk whether a segment is there cost a player one question for each
// piece of a film that wasn't stored. In a folder in which many files are being
// written that question waits with the writers, and the film ran at the speed of
// the folder. So the folder of a release that plays is listed once, and one that
// is new needs no list: from then on the index answers.

// knownLocked reports whether the index alone says what is stored of r.
func (c *Cache) knownLocked(r *release) bool { return r.listed || c.indexed.Load() }

// listPlayedLocked starts listing the folder of a release with a live playback
// pin. Until the list is in, each piece is still looked for on the disk.
func (c *Cache) listPlayedLocked(r *release) {
	if _, live := c.pins[r.id][livePlaybackPin]; !live || r.listing || c.knownLocked(r) || c.closed || c.shared != nil {
		return
	}
	r.listing = true
	r.users++
	c.listers.Add(1)
	go c.listRelease(r, r.unlinkGeneration)
}

func (c *Cache) listRelease(r *release, generation uint64) {
	defer c.listers.Done()
	defer c.releaseUse(r)
	listed := c.listFolder(r, generation)
	c.mu.Lock()
	r.listed = r.listed || listed
	c.mu.Unlock()
}

// listFolder adds what lies in the folder of r to the index and reports whether
// that is all.
func (c *Cache) listFolder(r *release, generation uint64) bool {
	f, err := os.Open(r.dir)
	if err != nil {
		return errors.Is(err, fs.ErrNotExist)
	}
	defer f.Close()
	if stored, err := readReleaseMeta(r.dir); err != nil || stored != r.id {
		return false
	}
	history := c.storedExperience(r.dir)
	for {
		entries, err := f.ReadDir(256)
		for _, de := range entries {
			seg, ok := parseSegName(de.Name())
			if !ok || !de.Type().IsRegular() {
				continue
			}
			info, _ := de.Info()
			c.accountSegment(context.Background(), r.id, seg, filepath.Join(r.dir, de.Name()), history, info, generation)
		}
		c.mu.Lock()
		closed := c.closed
		c.mu.Unlock()
		if closed || err != nil {
			return errors.Is(err, io.EOF)
		}
	}
}
