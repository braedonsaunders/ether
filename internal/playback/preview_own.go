package playback

import (
	"context"
	"errors"
	"os"
	"slices"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Previews ahead of time from a local file, whatever it's on: a disk, a network
// share or a mounted cloud service. Nothing asks which. What protects the plays
// is how the file behaves: everything that touches it or its path for these
// previews goes through ownWork, one at a time for the whole server.

const (
	// ownReadLimit covers opening the file too. A mounted service answers in a
	// few seconds. What takes longer ends previews ahead for the play.
	ownReadLimit = 10 * time.Second
	// The file rests this many times as long as the last work on it took.
	ownRestTimes = 9
	// Work that took longer than ownFetched was probably a download.
	ownFetched   = 100 * time.Millisecond
	ownFetchRest = 5 * time.Second
	// ownShortRest is short enough to wait for with a picture half read.
	ownShortRest = time.Second

	ownPreviewService = "local files"
)

var errOwnFileChanged = errors.New("the local file has changed")

// ownPreview is what previews ahead of time have of a generation's local file.
type ownPreview struct {
	key atomic.Pointer[string] // set once the file is open

	// Only the work in the one place uses these, and closeSource after it.
	// The play's own handle is left alone: a read elsewhere spoils the
	// system's read-ahead for it, and in a mounted service moves its stream.
	file *os.File
	info os.FileInfo

	// The last run read, for a picture that has to wait for its rest. Only the
	// one worker reads these.
	partAt int64
	part   []byte
}

// OwnPreviews returns the preview key of the local file behind input once
// previews may be made from it ahead of time, and whether they may be made
// now. It never touches the file or its path. The first call while the play
// is well has the file opened, and a later one knows the answer.
func (m *Manager) OwnPreviews(input string) (key string, now bool) {
	g := m.generationFor(input)
	if g == nil || !g.ownPreviewable() {
		return "", false
	}
	now = m.previewFetchReason(g) == ""
	if known := g.own.key.Load(); known != nil {
		return *known, now
	}
	if now && m.ownResting() == 0 && !m.ownPreviewReading.Load() {
		if index := g.previewIndex(); index.source != "" && len(index.points) != 0 {
			go func() { _ = m.ownWork(m.ownContext(g), g, nil) }()
		}
	}
	return "", false
}

func (m *Manager) ownContext(g *generation) context.Context {
	if g.ctx != nil {
		return g.ctx
	}
	return context.Background()
}

func (g *generation) ownPreviewable() bool {
	_, local := g.src.(core.LocalFileSource)
	return local && !g.sess.ownPreviewsOver.Load()
}

// ownResting is how long the local files still rest. Several plays can come
// from the same disk, so they rest together.
func (m *Manager) ownResting() time.Duration {
	if until := m.ownPreviewRest.Load(); until != nil {
		return max(0, time.Until(*until))
	}
	return 0
}

// ownWork opens the file behind g if need be, makes sure that its path still
// names it, and gives it to work. core.ErrPreviewBusy means later. An error or
// a slow file ends it for the play. Work that hangs keeps the only place and
// its references, but the caller goes on.
func (m *Manager) ownWork(ctx context.Context, g *generation, work func(*os.File) error) error {
	if rest := m.ownResting(); rest > ownShortRest {
		return core.ErrPreviewBusy
	} else if rest > 0 {
		timer := time.NewTimer(rest)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !g.ownPreviewable() {
		return core.ErrNotAvailable
	}
	if m.previewFetchReason(g) != "" || !m.ownPreviewReading.CompareAndSwap(false, true) {
		return core.ErrPreviewBusy
	}
	if !g.acquire() {
		m.ownPreviewReading.Store(false)
		return core.ErrNotAvailable
	}
	started, done := time.Now(), make(chan error, 1)
	go func() {
		err := errPreviewLayout // if it panics
		defer func() {
			_ = recover()
			took := time.Since(started)
			// The system's calls don't know of ctx, so an error is a real one
			// also when nobody waits for it any more.
			if err != nil || took >= ownReadLimit {
				g.sess.ownPreviewsOver.Store(true)
			}
			rest := ownRestTimes * took
			if took > ownFetched {
				rest = max(rest, ownFetchRest)
			}
			until := time.Now().Add(rest)
			m.ownPreviewRest.Store(&until)
			g.release()
			m.ownPreviewReading.Store(false)
			done <- err
		}()
		if err = g.openOwn(); err == nil && work != nil {
			err = work(g.own.file)
		}
	}()
	limit := time.NewTimer(ownReadLimit)
	defer limit.Stop()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-limit.C:
		g.sess.ownPreviewsOver.Store(true)
		return core.ErrNotAvailable
	}
}

// openOwn runs inside ownWork.
func (g *generation) openOwn() error {
	local := g.src.(core.LocalFileSource).LocalFile()
	if local == nil {
		return core.ErrNotAvailable
	}
	path := local.Name()
	if named, ok := g.src.(interface{ LocalFilePath() string }); ok {
		path = named.LocalFilePath()
	}
	same := func(a, b os.FileInfo) bool {
		return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
	}
	if g.own.file != nil {
		now, err := os.Stat(path)
		if err == nil && !same(g.own.info, now) {
			err = errOwnFileChanged
		}
		return err
	}
	key := core.TrickplayCacheKey(&core.PlaySession{Key: g.sess.ident.key, Resolution: g.res, Source: g.src})
	if key == "" {
		return errOwnFileChanged
	}
	played, err := local.Stat()
	if err != nil {
		return err
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err == nil && !same(played, info) {
		err = errOwnFileChanged
	}
	if err != nil {
		_ = file.Close()
		return err
	}
	g.own.file, g.own.info = file, info
	g.own.key.Store(&key)
	return nil
}

// WithOwnPreviewFile is WithLocalFile for work ahead of time, with a handle of
// its own and all the limits of such work.
func (m *Manager) WithOwnPreviewFile(ctx context.Context, input string, use func(*os.File) error) error {
	g := m.generationFor(input)
	if g == nil {
		return core.ErrNotAvailable
	}
	return m.ownWork(ctx, g, use)
}

// ownFile is a local file as a source of previews. All of it counts as here.
type ownFile struct {
	m    *Manager
	g    *generation
	size int64
}

func (ownFile) PreviewService() string { return ownPreviewService }
func (f ownFile) Size() int64          { return f.size }

// PreviewReserve is always true: what a system has read ahead can't be seen.
func (f ownFile) PreviewReserve(from, end int64) bool {
	return from >= 0 && from < end && end <= f.size
}
func (f ownFile) HeldParts() int                  { return 1 }
func (f ownFile) HeldFrom(off, limit int64) int64 { return max(0, min(limit, f.size-off)) }

func (f ownFile) ReadHeldAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	data, err := f.read(ctx, off, int64(len(p)))
	return copy(p, data), err
}

// read keeps what it has read until a run begins elsewhere. So a picture that
// needs a longer rest in the middle doesn't read its beginning again.
func (f ownFile) read(ctx context.Context, off, length int64) ([]byte, error) {
	o := &f.g.own
	have := o.partAt + int64(len(o.part)) - off
	if off < o.partAt || have < 0 {
		o.partAt, o.part, have = off, nil, 0
	}
	if have < length {
		more := make([]byte, length-have)
		err := f.m.ownWork(ctx, f.g, func(file *os.File) error {
			_, err := file.ReadAt(more, off+have)
			return err
		})
		if err != nil {
			return nil, err
		}
		o.part = append(o.part, more...)
	}
	return slices.Clone(o.part[off-o.partAt:][:length]), nil
}
