package transcode

import (
	"context"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/braedonsaunders/ether/internal/datafs"
	"github.com/braedonsaunders/ether/internal/segcache"
)

const DefaultPreviewDiskBytes = 256 << 20

const (
	defaultPreviewFiles = 32
	previewDiskHeadroom = 64 << 20
	aheadPreviewScratch = "ether-preview-ahead-work"
)

var errPreviewDiskFull = errors.New("preview does not fit in the disk allowance")

// PreviewDisk owns the node-local BIFs and staging files. The allowance
// covers both copies during replacement. Readers keep their file linked so
// an unlinked but open file cannot slip out of the disk accounting.
type PreviewDisk struct {
	dir      string
	maxFiles int
	limit    atomic.Int64
	usage    func(string) (total, free int64, err error)
	remove   func(string) error

	mu        sync.Mutex
	changing  bool
	trimDone  chan struct{}
	trimAgain bool
	readers   map[string]previewDiskReaders
	replacing string
}

type previewDiskReaders struct {
	count     int
	retryTrim bool
}

func NewPreviewDisk(dir string, bytes int64, maxFiles int) *PreviewDisk {
	if dir != "" {
		dir = filepath.Clean(dir)
	}
	if maxFiles <= 0 {
		maxFiles = defaultPreviewFiles
	}
	p := &PreviewDisk{dir: dir, maxFiles: maxFiles, usage: datafs.Usage, remove: os.Remove, readers: make(map[string]previewDiskReaders)}
	removePreviewStagingFiles(dir)
	if dir != "" {
		_ = os.RemoveAll(filepath.Join(dir, aheadPreviewScratch))
	}
	p.limit.Store(max(bytes, 0))
	if dir != "" {
		_, _ = p.trim(bytes, maxFiles, "")
	}
	return p
}

func (p *PreviewDisk) Budget() int64 { return p.limit.Load() }

// SetBudget changes admission immediately, including for a stage in flight.
func (p *PreviewDisk) SetBudget(bytes int64) {
	p.mu.Lock()
	p.limit.Store(max(bytes, 0))
	p.mu.Unlock()
}

// Trim removes what can go. A stage already in flight trims when it leaves.
func (p *PreviewDisk) Trim() {
	p.mu.Lock()
	if p.changing {
		p.mu.Unlock()
		return
	}
	p.changing = true
	p.trimDone = make(chan struct{})
	p.mu.Unlock()
	p.finishChange()
}

// A trim can be waited out. A concurrent save still owns the staging place.
func (p *PreviewDisk) beginWrite(ctx context.Context) bool {
	for {
		p.mu.Lock()
		if p.limit.Load() == 0 {
			p.mu.Unlock()
			return false
		}
		if !p.changing {
			p.changing = true
			p.mu.Unlock()
			return true
		}
		done := p.trimDone
		p.mu.Unlock()
		if done == nil || ctx.Err() != nil {
			return false
		}
		select {
		case <-done:
		case <-ctx.Done():
			return false
		}
	}
}

// If the cap changed during trimming, the mutator takes another pass. It
// releases the mutation place under the same lock as a budget change.
func (p *PreviewDisk) finishChange() {
	for {
		p.mu.Lock()
		p.trimAgain = false
		limit := p.limit.Load()
		p.mu.Unlock()
		_, _ = p.trim(limit, p.maxFiles, "")
		p.mu.Lock()
		done := limit == p.limit.Load() && !p.trimAgain
		if done {
			p.changing = false
			if p.trimDone != nil {
				close(p.trimDone)
				p.trimDone = nil
			}
		}
		p.mu.Unlock()
		if done {
			return
		}
	}
}

func (p *PreviewDisk) beginRead(path string) (func(), bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.replacing == path {
		return nil, false
	}
	reader := p.readers[path]
	reader.count++
	p.readers[path] = reader
	return func() { p.endRead(path) }, true
}

func (p *PreviewDisk) endRead(path string) {
	p.mu.Lock()
	reader := p.readers[path]
	reader.count--
	if reader.count > 0 {
		p.readers[path] = reader
		p.mu.Unlock()
		return
	}
	delete(p.readers, path)
	startTrim := reader.retryTrim && !p.changing
	if reader.retryTrim {
		p.trimAgain = true
	}
	if startTrim {
		p.changing = true
		p.trimDone = make(chan struct{})
	}
	p.mu.Unlock()
	if startTrim {
		go p.finishChange()
	}
}

// replace runs a removal or replacement only if the existing file has no
// reader. The marking lock never spans an operation on disk.
func (p *PreviewDisk) replace(path string, trim bool, change func() error) (bool, error) {
	p.mu.Lock()
	if reader := p.readers[path]; reader.count != 0 {
		if trim {
			reader.retryTrim = true
			p.readers[path] = reader
		}
		p.mu.Unlock()
		return false, nil
	}
	p.replacing = path
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.replacing = ""
		p.mu.Unlock()
	}()
	return true, change()
}

func (p *PreviewDisk) trim(limit int64, maxFiles int, keep string) (int64, error) {
	entries, err := os.ReadDir(p.dir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var files []os.FileInfo
	var total int64
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) != ".bif" && !strings.HasPrefix(entry.Name(), ".preview-") {
			continue
		}
		info, err := entry.Info()
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return 0, err
		}
		if info.Mode().IsRegular() {
			total += info.Size()
			files = append(files, info)
		}
	}
	slices.SortFunc(files, func(a, b os.FileInfo) int { return a.ModTime().Compare(b.ModTime()) })
	remaining := len(files)
	for _, file := range files {
		if total <= limit && remaining <= maxFiles {
			break
		}
		path := filepath.Join(p.dir, file.Name())
		if path == keep {
			continue
		}
		removed, err := p.replace(path, true, func() error { return p.remove(path) })
		if removed && (err == nil || errors.Is(err, os.ErrNotExist)) {
			total -= file.Size()
			remaining--
		}
	}
	return total, nil
}

// Keep a separate margin above the media reserve: its writer measures
// free space independently and can have writes in flight on this volume.
func (p *PreviewDisk) hasDiskRoom(size int64) bool {
	volume, free, err := p.usage(p.dir)
	return err == nil && volume > 0 && size <= free-segcache.MinFreeBytes(volume)-previewDiskHeadroom
}

func (p *PreviewDisk) store(ctx context.Context, path string, size int64, maySave func() bool, write func(io.Writer) error) (bool, error) {
	if !p.beginWrite(ctx) {
		return false, nil
	}
	defer p.finishChange()
	if size > p.limit.Load() || maySave != nil && !maySave() {
		return false, nil
	}
	if err := os.MkdirAll(p.dir, 0700); err != nil {
		return false, err
	}
	if !p.hasDiskRoom(size) {
		return false, nil
	}
	resident, err := p.trim(p.limit.Load()-size, math.MaxInt, path)
	if err != nil {
		return false, err
	}
	needed := resident + size
	if needed > p.limit.Load() || maySave != nil && !maySave() {
		return false, nil
	}
	file, err := os.CreateTemp(p.dir, ".preview-*")
	if err != nil {
		return false, err
	}
	defer p.remove(file.Name())
	stage := previewStage{disk: p, file: file, needed: needed, remaining: size, maySave: maySave}
	err = write(&stage)
	closeErr := file.Close()
	if errors.Is(err, errPreviewDiskFull) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if closeErr != nil {
		return false, closeErr
	}
	if needed > p.limit.Load() || maySave != nil && !maySave() {
		return false, nil
	}
	return p.replace(path, false, func() error { return os.Rename(file.Name(), path) })
}

type previewStage struct {
	disk      *PreviewDisk
	file      *os.File
	needed    int64
	remaining int64
	maySave   func() bool
}

func (w *previewStage) Write(p []byte) (int, error) {
	if int64(len(p)) > w.remaining || w.needed > w.disk.limit.Load() || w.maySave != nil && !w.maySave() {
		return 0, errPreviewDiskFull
	}
	n, err := w.file.Write(p)
	w.remaining -= int64(n)
	return n, err
}
