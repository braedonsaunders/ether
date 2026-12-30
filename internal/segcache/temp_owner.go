package segcache

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/datafs"
)

// One OS lock identifies all segment temporaries of this cache, even
// between closing a file and publishing it. PIDs need not be unique
// across machines. No lock operation is needed per piece.
type tempOwner struct {
	file *os.File
	name string
	refs atomic.Int32
}

func (o *tempOwner) open(dir string) {
	f, err := os.CreateTemp(dir, ".writer-*")
	if err != nil {
		return
	}
	if datafs.TryLock(f) != nil {
		f.Close()
		os.Remove(f.Name())
		return
	}
	o.file = f
	o.name = filepath.Base(f.Name())
	o.refs.Store(1)
}

// Close drops the cache's reference. An outstanding write keeps its
// name protected until it finishes, without making Close wait.
func (o *tempOwner) release() {
	if o.refs.Add(-1) == 0 && o.file != nil {
		o.file.Close()
		os.Remove(o.file.Name())
	}
}

func (c *Cache) abandonedTemp(de os.DirEntry) bool {
	piece, tail, ok := strings.Cut(de.Name(), ".writer-")
	if !ok {
		// Older writers and metadata files have no ownership record.
		info, err := de.Info()
		return err == nil && time.Since(info.ModTime()) > time.Hour
	}
	if _, ok := parseSegName(piece); !ok {
		return false
	}
	token, _, ok := strings.Cut(tail, ".")
	if !ok || token == "" || strings.Trim(token, "0123456789") != "" {
		return false
	}
	name := ".writer-" + token
	if name == c.temps.name {
		return false
	}
	path := filepath.Join(c.dir, name)
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	err = datafs.TryLock(f)
	f.Close()
	if err != nil {
		return false
	}
	// The process died without releasing its marker.
	os.Remove(path)
	return true
}
