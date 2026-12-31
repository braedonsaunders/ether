package playback

import (
	"cmp"
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/datafs"
)

// Previews ahead of time from a local file. On disks and shares the whole file
// counts as here, and what protects the plays is how the file behaves:
// everything that touches it or its path for these previews goes through
// ownWork, one at a time for the whole server. On a mounted cloud service
// nothing is read at all, see preview_passing.go.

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

	// Only the work in the one place uses these. The source closes the file.
	file *os.File
	info os.FileInfo

	// What has been read for something that needs another read after a rest.
	// Only the one worker uses these.
	runs    []ownRun
	runsFor int64 // the picture's place in the file, or ownRunsStored

	backing atomic.Pointer[datafs.Backing]
	passing passing
}

type ownRun struct {
	at   int64
	data []byte
}

const ownRunsStored = -1 // for what finds a stored preview

// ownReadFor keeps the runs only for whoever comes back. The viewer can have
// moved on during a rest.
func (g *generation) ownReadFor(what int64) {
	if g.own.runsFor != what {
		g.own.runs, g.own.runsFor = nil, what
	}
}

// ownReadDone forgets the runs, unless the reader comes back for the rest.
func (g *generation) ownReadDone(err error) {
	if !errors.Is(err, core.ErrPreviewBusy) {
		g.own.runs = nil
	}
}

// OwnPreviews returns the preview key of the local file behind input once
// previews may be made from it ahead of time, whether they may be made now, and
// how long local files still rest. It never touches the file or its path. The
// first call while the play is well has the file opened, and a later one knows
// the answer.
func (m *Manager) OwnPreviews(input string) (key string, now bool, rest time.Duration) {
	g := m.generationFor(input)
	if g == nil || !g.ownPreviewable() {
		return "", false, 0
	}
	now, rest = m.previewFetchReason(g) == "", m.ownResting()
	if known := g.own.key.Load(); known != nil {
		if now && rest == 0 && g.wantsMP4Setup() {
			go m.findMP4Setup(m.ownContext(g), g)
		}
		return *known, now, rest
	}
	if now && rest == 0 && !m.ownPreviewReading.Load() {
		if index := g.previewIndex(); index.source != "" && len(index.points) != 0 {
			go func() {
				ctx := m.ownContext(g)
				if m.askBacking(g) && m.ownWork(ctx, g, nil) == nil && g.wantsMP4Setup() {
					m.findMP4Setup(ctx, g)
				}
			}()
		}
	}
	return "", false, rest
}

// wantsMP4Setup reports whether pictures of the play wait for the setup. On a
// mounted service it comes from passing bytes.
func (g *generation) wantsMP4Setup() bool {
	s := &g.preview.setup
	return !s.over.Load() && !s.busy.Load() && !g.onService() && g.lacksMP4Setup()
}

// findMP4Setup looks for the setup in the file, and a rest can end that for
// now. The facts of a library scan don't have it.
func (m *Manager) findMP4Setup(ctx context.Context, g *generation) {
	s := &g.preview.setup
	if !s.busy.CompareAndSwap(false, true) {
		return
	}
	defer s.busy.Store(false)
	_ = g.searchMP4Setup(g.src.Size(), func(off, length int64) ([]byte, error) {
		data := make([]byte, length)
		return data, m.ownWork(ctx, g, func(file *os.File) error { _, err := file.ReadAt(data, off); return err })
	})
}

func (m *Manager) ownContext(g *generation) context.Context {
	if g.ctx != nil {
		return g.ctx
	}
	return context.Background()
}

func (g *generation) ownPreviewable() bool {
	_, local := g.from().(core.LocalPreviewSource)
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
	// Everything here can change while somebody else has the place, or while the
	// file is opened or looked at.
	may := func() error {
		if !g.ownPreviewable() {
			return core.ErrNotAvailable
		}
		if m.previewFetchReason(g) != "" {
			return core.ErrPreviewBusy
		}
		return ctx.Err() // last, because the other questions take their time
	}
	backing := g.own.backing.Load()
	if backing == nil {
		return core.ErrPreviewBusy // OwnPreviews asks
	}
	service := *backing == datafs.Service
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
	if !m.ownPreviewReading.CompareAndSwap(false, true) {
		return core.ErrPreviewBusy
	}
	err := may()
	if err == nil && m.ownResting() > 0 {
		err = core.ErrPreviewBusy
	}
	if err == nil && !g.acquire() {
		err = core.ErrNotAvailable
	}
	if err != nil {
		m.ownPreviewReading.Store(false)
		return err
	}
	started, done := time.Now(), make(chan error, 1)
	go func() {
		err, left := errPreviewLayout, error(nil) // the first if it panics
		defer func() {
			_ = recover()
			took := time.Since(started)
			// The system's calls don't know of ctx, so an error is a real one
			// also when nobody waits for it any more.
			if err != nil || took >= ownReadLimit {
				g.endOwnPreviews()
			}
			rest := ownRestTimes * took
			if took > ownFetched {
				rest = max(rest, ownFetchRest)
			}
			until := time.Now().Add(rest)
			m.ownPreviewRest.Store(&until)
			g.release()
			m.ownPreviewReading.Store(false)
			done <- cmp.Or(err, left)
		}()
		if err, left = nil, ctx.Err(); left != nil {
			return
		}
		if err = g.openOwn(service); err != nil || work == nil {
			return
		}
		if left = may(); left == nil && time.Since(started) >= ownReadLimit {
			left = core.ErrNotAvailable
		}
		if left == nil {
			if err = work(g.own.file); err == nil {
				err = g.openOwn(service) // what was read may be of a newer revision
			}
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
		g.endOwnPreviews()
		return core.ErrNotAvailable
	}
}

func (g *generation) endOwnPreviews() {
	g.sess.ownPreviewsOver.Store(true)
	g.own.passing.end()
}

// openOwn runs inside ownWork. From a mounted service the play's own handle does,
// because only the file's attributes are asked for.
func (g *generation) openOwn(service bool) error {
	src := g.from().(core.LocalPreviewSource)
	same := func(a, b os.FileInfo) bool {
		return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
	}
	if g.own.file != nil {
		path := g.own.file.Name()
		if named, ok := src.(interface{ LocalFilePath() string }); ok {
			path = named.LocalFilePath()
		}
		now, err := os.Stat(path)
		if err == nil && !same(g.own.info, now) {
			err = errOwnFileChanged
		}
		return err
	}
	open := src.LocalPreviewFile
	if service {
		open = func() (*os.File, error) { return src.LocalFile(), nil }
	}
	file, err := open()
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err != nil {
		return err
	}
	played, err := src.LocalFile().Stat()
	if err != nil {
		return err
	}
	// The key is made from what the file is now. An edit in the meantime must
	// not leave pictures of one revision under the key of another.
	key := core.TrickplayCacheKey(&core.PlaySession{Key: g.sess.ident.key, Resolution: g.res, Source: g.src})
	after, err := file.Stat()
	if err != nil {
		return err
	}
	if service {
		// Bytes have been copied since the play opened the file.
		g.mu.Lock()
		opened := g.observation.Revision
		g.mu.Unlock()
		if opened == "" || opened != core.SourceRevision(&core.PlaySession{Key: g.sess.ident.key, Source: g.src}) {
			return errOwnFileChanged
		}
	}
	if film, ok := g.src.(core.AddressSource); ok {
		// Its revision is that of the beginning, when the address had the film.
		if began := film.FileIdentity(); info.Size() != began.Size || info.ModTime().UnixNano() != began.MtimeNS {
			return errOwnFileChanged
		}
	}
	if key == "" || info.Size() != g.src.Size() || !same(info, played) || !same(info, after) {
		return errOwnFileChanged
	}
	g.own.file, g.own.info = file, info
	g.own.key.Store(&key)
	return nil
}

// ReadOwnPreviewFile is WithLocalFile for reads ahead of time, with all the
// limits of previews. Each read is work of its own. After core.ErrPreviewBusy
// the next call finds what this one has read. On a mounted service it's
// errors.ErrUnsupported: nothing is read there.
func (m *Manager) ReadOwnPreviewFile(ctx context.Context, input string, use func(r io.ReaderAt, size int64) error) error {
	g := m.generationFor(input)
	if g == nil || !g.ownPreviewable() {
		return core.ErrNotAvailable
	}
	if g.onService() {
		return errors.ErrUnsupported
	}
	src := ownFile{m, g, g.src.Size()}
	g.ownReadFor(ownRunsStored)
	err := use(ownReader{ctx, src}, src.size)
	g.ownReadDone(err)
	return err
}

type ownReader struct {
	ctx context.Context
	ownFile
}

func (r ownReader) ReadAt(p []byte, off int64) (int, error) {
	return r.ReadHeldAtContext(r.ctx, p, off)
}

// ownFile is a local file as a source of previews. All of it counts as here,
// but on a mounted service only what has passed on its way to the play.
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

func (f ownFile) HeldParts() int {
	if f.g.onService() {
		return f.g.own.passing.wholeSpans()
	}
	return 1
}

func (f ownFile) HeldFrom(off, limit int64) int64 {
	if f.g.onService() {
		return max(0, min(limit, int64(len(f.g.own.passing.span(off)))))
	}
	return max(0, min(limit, f.size-off))
}

func (f ownFile) ReadHeldAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	data, err := f.read(ctx, off, int64(len(p)))
	return copy(p, data), err
}

// read keeps what it has read until ownReadDone. So whoever needs a longer rest
// in the middle doesn't read the beginning again.
func (f ownFile) read(ctx context.Context, off, length int64) ([]byte, error) {
	if f.g.onService() {
		return f.readPassing(ctx, off, length)
	}
	o := &f.g.own
	i := slices.IndexFunc(o.runs, func(r ownRun) bool { return off >= r.at && off <= r.at+int64(len(r.data)) })
	if i < 0 {
		o.runs, i = append(o.runs, ownRun{at: off}), len(o.runs)
	}
	run := &o.runs[i]
	if have := run.at + int64(len(run.data)) - off; have < length {
		more := make([]byte, length-have)
		err := f.m.ownWork(ctx, f.g, func(file *os.File) error {
			_, err := file.ReadAt(more, off+have)
			return err
		})
		if err != nil {
			return nil, err
		}
		run.data = append(run.data, more...)
	}
	return slices.Clone(run.data[off-run.at:][:length]), nil
}
