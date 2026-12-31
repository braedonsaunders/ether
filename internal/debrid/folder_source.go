package debrid

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/webfolder"
)

// folderLink is what a payload knows about the library folder of its film. It
// has the login, so it stays in memory: Payload.Encode doesn't see it.
type folderLink struct {
	grant   webfolder.Grant
	version string // of the folder's file, so that bytes of an older one are never used
}

// engineKey keeps plays with another setting of the address or another version
// of the file apart.
func (l *folderLink) engineKey(id, link string) string {
	sum := sha256.New()
	sum.Write(l.grant.Secret())
	_, _ = fmt.Fprintf(sum, "\x00%d\x00%s\x00%s", l.grant.Number, link, l.version)
	return strings.Join([]string{id, "folder", hex.EncodeToString(sum.Sum(nil))}, "\x00")
}

// FolderSource reads a film of a library folder from the web address of the
// folder. To a player it is the folder's film, so it only passes on what helps to
// read from a service. When neither the address nor the folder delivers, the play
// has the same trouble as with any film of a folder.
type FolderSource struct {
	web  *httpSource
	file webfolder.File
	way  folderWay
}

var (
	_ core.AddressSource           = (*FolderSource)(nil)
	_ core.ConcurrentRangeReaderAt = (*FolderSource)(nil)
	_ core.MetadataReaderAt        = (*FolderSource)(nil)
	_ core.PrefetchReaderAt        = (*FolderSource)(nil)
	_ core.AnalysisReaderAt        = (*FolderSource)(nil)
	_ core.ProviderFetchStopper    = (*FolderSource)(nil)
	_ core.SourceDeliveryReporter  = (*FolderSource)(nil)
	_ core.BufferedSource          = (*FolderSource)(nil)
	_ core.PlaybackDurationSetter  = (*FolderSource)(nil)
	_ core.PlaybackRateSetter      = (*FolderSource)(nil)
	_ core.HeldReaderAt            = (*FolderSource)(nil)
	_ core.PreviewSource           = (*FolderSource)(nil)
)

// OpenFolder opens a film at the address of its folder, for a play that has just
// compared its start with the folder's file.
func (e *Engine) OpenFolder(ctx context.Context, file webfolder.File) (*FolderSource, error) {
	p, ok := folderPayload(file.Grant, file.Rel)
	if !ok || file.Size <= 0 || e.svc == nil {
		return nil, webfolder.NotFound
	}
	p.folder.version = strconv.FormatInt(file.Identity.MtimeNS, 10)
	p.Key, p.ReleaseID, p.Release, p.Path, p.Size = "folder", file.ReleaseID, file.Name, file.Name, file.Size
	f, err := e.acquire(ctx, file.ReleaseID, p)
	if file.Grant.Ended() {
		if err == nil {
			e.releaseFile(f)
		}
		return nil, webfolder.Changed
	}
	if err != nil {
		return nil, webfolder.Broken
	}
	f.mu.Lock()
	f.mediaHealthyKey = mediaPauseKey(folderPauses, f.pl.URL) // it has just answered
	f.mu.Unlock()
	s := &FolderSource{web: newSource(context.WithoutCancel(ctx), f), file: file}
	s.web.folder.start, s.web.folder.tail = file.Start, file.Tail
	s.way.stop, s.way.finish = s.web.StopFetching, sync.OnceValue(s.web.Close)
	s.way.begin(ctx, file)
	if file.Tail == nil && openTailPrefetchAllowed(ctx) {
		e.startTailPrefetch(s.web.ctx, f)
	}
	return s, nil
}

func (s *FolderSource) ReadAt(p []byte, off int64) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), readAtDefaultBudget)
	defer cancel()
	return s.ReadAtContext(ctx, p, off)
}

func (s *FolderSource) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	// It doesn't end when another reader jumps. Its request ends with it, although its
	// caller may go on.
	ctx, stop := context.WithCancel(context.WithValue(ctx, ordinaryReadKey{}, true))
	defer stop()
	return s.ReadAtConcurrentContext(ctx, p, off)
}

func (s *FolderSource) ReadAtConcurrentContext(ctx context.Context, p []byte, off int64) (int, error) {
	return s.way.read(ctx, p, off, waited(ctx), s.door(s.web.ReadAtConcurrentContext, true))
}

func (s *FolderSource) ReadMetadataAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	return s.way.read(ctx, p, off, waited(ctx), s.door(s.web.ReadMetadataAtContext, false))
}

func (s *FolderSource) ReadAtPrefetchContext(ctx context.Context, p []byte, off int64) (int, error) {
	return s.way.read(ctx, p, off, false, s.door(s.web.ReadAtPrefetchContext, false))
}

func (s *FolderSource) ReadAtAnalysisContext(ctx context.Context, p []byte, off int64) (int, error) {
	return s.way.read(ctx, p, off, false, s.door(s.web.ReadAtAnalysisContext, false))
}

// The start and the end of the film were asked for together with the comparison, so
// that a play waits for the service once. They are held for the whole play. Whoever
// wants bytes of the address asks held first: held bytes always win, so that no two
// reads see different ones, and they are never asked for again.

// held is the piece that has the byte at off, or nil, and where that ends.
func (s *FolderSource) held(off, end int64) (*webfolder.Piece, int64) {
	for _, p := range []*webfolder.Piece{s.file.Start, s.file.Tail} {
		from, to := p.Span()
		if from <= off && off < to {
			return p, min(end, to)
		}
		if off < from && from < to {
			end = min(end, from)
		}
	}
	return nil, end
}

// door is the way to the address for every read. player is one that shows how far the
// film has been played.
func (s *FolderSource) door(read folderRead, player bool) folderRead {
	return func(ctx context.Context, p []byte, off int64) (n int, err error) {
		if off < 0 {
			return read(ctx, p, off)
		}
		for n < len(p) {
			at := off + int64(n)
			if at >= s.file.Size {
				return n, io.EOF
			}
			if err := cmp.Or(ctx.Err(), s.web.ctx.Err()); err != nil { // no request for a read that has ended
				return n, err
			}
			piece, end := s.held(at, off+int64(len(p)))
			if piece != nil {
				if player {
					s.web.jumpToHeld(ctx, at, end)
				}
				n += s.readPiece(ctx, piece, p[n:end-off], at)
				if player && piece == s.file.Start {
					s.loadNext(off + int64(n))
				}
				continue
			}
			more, err := read(ctx, p[n:end-off], at)
			n += more
			if err != nil && (!errors.Is(err, io.EOF) || off+int64(n) < s.file.Size) || at+int64(more) < min(end, s.file.Size) {
				return n, err
			}
			if player {
				s.way.delivers.Store(true)
			}
		}
		return n, nil
	}
}

func (s *FolderSource) readPiece(ctx context.Context, piece *webfolder.Piece, p []byte, off int64) int {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	defer context.AfterFunc(s.web.ctx, stop)()
	return piece.Read(ctx, p, off)
}

// FolderFile implements core.AddressSource.
func (s *FolderSource) FolderFile() core.MediaSource { return s.way.folder() }

// ReadsAddress implements core.AddressSource.
func (s *FolderSource) ReadsAddress() bool { return !s.way.left.Load() }

// LeaveAddress implements core.AddressSource.
func (s *FolderSource) LeaveAddress() { s.way.leave(webfolder.NoAnswer) }

// StopFetching ends the reading from the address, without going back.
func (s *FolderSource) StopFetching() {
	s.way.end()
	s.web.StopFetching()
}

// Close implements io.Closer.
func (s *FolderSource) Close() error { return s.way.close() }

// FileIdentity implements core.AddressSource.
func (s *FolderSource) FileIdentity() core.FileIdentity { return s.file.Identity }

// OpenFile implements core.AddressSource.
func (s *FolderSource) OpenFile(ctx context.Context) (core.MediaSource, error) {
	return s.file.Open(ctx)
}

// AddressEnded implements core.AddressSource.
func (s *FolderSource) AddressEnded() bool { return s.file.Grant.Ended() || s.way.left.Load() }

// Name is the file's name in the library.
func (s *FolderSource) Name() string { return s.file.Name }

// PlaybackFilename is no path, so that nobody sees where the folder's service
// keeps the film.
func (s *FolderSource) PlaybackFilename() string { return s.file.Name }

// Size implements core.MediaSource.
func (s *FolderSource) Size() int64 { return s.web.Size() }

// ReleaseID implements core.MediaSource.
func (s *FolderSource) ReleaseID() string { return s.web.ReleaseID() }

// SourceDelivery implements core.SourceDeliveryReporter.
func (s *FolderSource) SourceDelivery() core.SourceDelivery { return s.web.SourceDelivery() }

// BufferedAhead implements core.BufferedSource.
func (s *FolderSource) BufferedAhead() int64 { return s.web.BufferedAhead() }

// SetPlaybackDuration implements core.PlaybackDurationSetter.
func (s *FolderSource) SetPlaybackDuration(d time.Duration) { s.web.SetPlaybackDuration(d) }

// SetPlaybackRate implements core.PlaybackRateSetter.
func (s *FolderSource) SetPlaybackRate(bytesPerSecond int64) { s.web.SetPlaybackRate(bytesPerSecond) }

// SetPlaybackPaused stops and resumes the reading ahead.
func (s *FolderSource) SetPlaybackPaused(paused bool) { s.web.SetPlaybackPaused(paused) }

// ReleasePausedBuffers gives memory back while nobody watches.
func (s *FolderSource) ReleasePausedBuffers() { s.web.ReleasePausedBuffers() }

// PrefetchPlaybackRange loads what the player wants next. Its requests belong to the
// play.
func (s *FolderSource) PrefetchPlaybackRange(ctx context.Context, window *core.WarmReadWindow, offset, length int64) (start, next int64, err error) {
	ctx, stop := context.WithCancel(context.WithValue(ctx, runSourceKey{}, s.web.ctx))
	defer stop()
	s.web.folder.reserves.Add(1)
	defer s.web.folder.reserves.Add(-1)
	defer context.AfterFunc(s.web.ctx, stop)()
	defer func() {
		if err != nil && s.web.ctx.Err() != nil {
			err = core.ErrNotAvailable // from here
		}
	}()
	start, next = offset, offset
	for limit := min(offset+length, s.file.Size); next < limit; {
		if err := ctx.Err(); err != nil {
			return start, next, err
		}
		piece, end := s.held(next, limit)
		if piece != nil {
			next = end
			continue
		}
		from, to, err := s.web.PrefetchPlaybackRange(ctx, window, next, end-next)
		if from > next { // it went on where the player is now
			start = from
		}
		next = to
		if err != nil || to < end {
			return start, next, err
		}
	}
	return start, next, nil
}

// HeldParts implements core.HeldReaderAt.
func (s *FolderSource) HeldParts() int {
	here := s.file.Start.Here(0)
	if from, to := s.file.Tail.Span(); from < to {
		here += s.file.Tail.Here(from)
	}
	return s.web.HeldParts() + int(here/s.web.f.e.block)
}

// here goes over the film's bytes from off to end that are here in a row, and returns
// where they stop.
func (s *FolderSource) here(off, end int64, web func(from, to int64) int64) int64 {
	for off < end {
		piece, to := s.held(off, end)
		n := int64(0)
		if piece != nil {
			n = min(piece.Here(off), to-off)
		} else {
			n = web(off, to)
		}
		if off += n; off < to {
			break
		}
	}
	return off
}

// HeldFrom implements core.HeldReaderAt.
func (s *FolderSource) HeldFrom(off, limit int64) int64 {
	if off < 0 || off >= s.file.Size || limit <= 0 {
		return 0
	}
	return s.here(off, off+min(limit, s.file.Size-off), func(from, to int64) int64 { return s.web.HeldFrom(from, to-from) }) - off
}

// ReadHeldAtContext implements core.HeldReaderAt.
func (s *FolderSource) ReadHeldAtContext(ctx context.Context, p []byte, off int64) (n int, err error) {
	for n < len(p) {
		at := off + int64(n)
		piece, end := s.held(at, off+int64(len(p)))
		if piece == nil {
			more, err := s.web.ReadHeldAtContext(ctx, p[n:end-off], at)
			if n += more; err != nil {
				return n, err
			}
			continue
		}
		if err := ctx.Err(); err != nil {
			return n, err
		}
		if piece.Here(at) == 0 {
			return n, core.ErrNotAvailable
		}
		n += piece.Read(ctx, p[n:end-off], at)
	}
	return n, nil
}

// PreviewService implements core.PreviewSource.
func (s *FolderSource) PreviewService() string { return s.web.PreviewService() }

// PreviewReserve implements core.PreviewSource.
func (s *FolderSource) PreviewReserve(from, end int64) bool {
	if from < 0 || end <= from || end > s.file.Size {
		return false
	}
	return s.here(from, end, func(from, to int64) int64 {
		if s.web.PreviewReserve(from, to) {
			return to - from
		}
		return 0
	}) == end
}

// FillPreview implements core.PreviewSource. It loads one stretch at a time.
func (s *FolderSource) FillPreview(ctx context.Context, off, length int64) (core.PreviewCost, error) {
	if off < 0 || length <= 0 {
		return core.PreviewCost{}, core.ErrNotAvailable
	}
	end := off + min(length, s.file.Size-off)
	for off < end {
		piece, to := s.held(off, end)
		if piece == nil && s.web.HeldFrom(off, to-off) < to-off {
			return s.web.FillPreview(ctx, off, to-off)
		}
		off = to
	}
	return core.PreviewCost{}, nil
}

// DeliveredToPlay implements core.PreviewSource.
func (s *FolderSource) DeliveredToPlay(off, length int64) { s.web.DeliveredToPlay(off, length) }
