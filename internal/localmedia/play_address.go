package localmedia

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/webfolder"
)

// Playing from the web address of a folder. The folder and the address begin
// together. The address only gets the play if it shows the same film within a
// short time, so that no address can hold a play up for long.

const (
	// addressWait is for the start of the film and the opening. Services behind a
	// mount take up to two seconds for a place that nobody has read lately. A
	// service that refuses is not waited for.
	addressWait     = 2500 * time.Millisecond
	addressStart    = 3 << 20 // what is asked for at once, with the proof at its start
	addressTail     = 2 << 20 // and at the end, where the index often is
	addressFailures = 3       // in a row
	addressRest     = 5 * time.Minute
)

// addressUse is one setting of a folder's address, and how it did for plays.
type addressUse struct {
	number   int64
	ctx      context.Context // ends when the owner changes the address
	end      context.CancelFunc
	sealed   string // what address was read from
	address  webfolder.Address
	failures int
	rest     time.Time
}

type addressUses struct {
	mu     sync.Mutex
	number int64 // of the last setting
	roots  map[int64]*addressUse
	plays  map[int64]int // open from the folder although it has an address, by file
}

// addressNow is the present setting of a folder. It is taken before a look at
// what is stored: a change after that ends it.
func (s *Service) addressNow(root int64) *addressUse {
	u := &s.addresses
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.now(root)
}

// addressGrant is for an address that the owner has typed.
func (s *Service) addressGrant(root int64) webfolder.Grant {
	use := s.addressNow(root)
	return webfolder.Grant{Number: use.number, Until: use.ctx}
}

func (u *addressUses) now(root int64) *addressUse {
	use := u.roots[root]
	if use == nil {
		u.number++
		use = &addressUse{number: u.number}
		use.ctx, use.end = context.WithCancel(context.Background())
		if u.roots == nil {
			u.roots = make(map[int64]*addressUse)
		}
		u.roots[root] = use
	}
	return use
}

// addressFor returns the address that a play of file may try.
func (s *Service) addressFor(ctx context.Context, root Root, file int64) (*addressUse, webfolder.Grant, bool) {
	none := webfolder.Grant{}
	if s.openAddress == nil || s.readAddress == nil || s.addressUsable != nil && !s.addressUsable() {
		return nil, none, false
	}
	use := s.addressNow(root.ID)
	if err := s.db.QueryRowContext(ctx, `SELECT address FROM local_roots WHERE id=?`, root.ID).Scan(&root.address); err != nil {
		return nil, none, false
	}
	u := &s.addresses
	u.mu.Lock()
	defer u.mu.Unlock()
	if use.ctx.Err() != nil {
		return nil, none, false
	}
	if use.sealed != root.address {
		if use.sealed != "" { // changed by another server on the same database
			use.end()
			delete(u.roots, root.ID)
			use = u.now(root.ID)
		}
		use.sealed, use.address = root.address, s.address(root)
	}
	// Another play reads the film through the mount already, and keeps it in
	// the mount's cache. A second way would only load it twice.
	grant := webfolder.Grant{Address: use.address, Number: use.number, Until: use.ctx}
	return use, grant, use.address.Set() && !s.now().Before(use.rest) && u.plays[file] == 0
}

// endAddress ends the present setting of a folder's address, so that its login is
// not sent any more.
func (s *Service) endAddress(root int64) {
	u := &s.addresses
	u.mu.Lock()
	defer u.mu.Unlock()
	if use := u.roots[root]; use != nil {
		use.end()
		delete(u.roots, root)
	}
}

// addressWorked is told of a play that the address delivered to the end.
func (s *Service) addressWorked(use *addressUse) {
	s.addresses.mu.Lock()
	use.failures = 0
	s.addresses.mu.Unlock()
}

func (s *Service) addressFailed(root int64, use *addressUse, why error) {
	reason := webfolder.Broken
	if failure, ok := errors.AsType[webfolder.Failure](why); ok {
		reason = failure
	}
	s.addresses.mu.Lock()
	use.failures++
	rests := use.failures >= addressFailures
	if rests {
		use.failures, use.rest = 0, s.now().Add(addressRest)
	}
	s.addresses.mu.Unlock()
	s.log.Info("a play reads from the folder, not from its web address", "root", root, "reason", string(reason), "rests", rests)
}

// addressable reports a film that is one plain file.
func addressable(f File, stack stackManifest) bool {
	return f.Kind == KindVideo && len(stack.members) == 0 && f.Size >= addressProof && !strings.EqualFold(path.Ext(f.RelPath), ".iso")
}

// addressTry is a play that asks the address beside the folder. The folder's side
// runs where its file is opened, as a mount can hang.
type addressTry struct {
	s         *Service
	root      Root
	file      File
	ask       func(rel string) // at once
	asked     string           // below the address
	late      <-chan time.Time // when the address has had its time
	start     folderStart
	resolving func(string) (string, error)
}

// before asks the address for the film that is about to be opened at full.
func (t *addressTry) before(ctx context.Context, full string) {
	t.resolving = t.s.ownResolver(ctx, t.root)
	if real, err := t.resolving(full); err == nil {
		if place, ok := t.s.addressPlace(ctx, t.root, real); ok {
			t.asked, t.late = place.rel, t.s.addressLate()
			t.ask(place.rel)
		}
	}
}

// openPlay opens a film of a folder that has a web address, from the folder or
// from there. open is the ordinary way.
func (s *Service) openPlay(ctx context.Context, root Root, f File, releaseID string, open func(*addressTry) (core.MediaSource, error)) (core.MediaSource, error) {
	use, grant, ok := s.addressFor(ctx, root, f.ID)
	if !ok {
		src, err := open(nil)
		return s.countPlay(f.ID, src), err
	}
	pieces := addressPieces{s: s, grant: grant, size: f.Size}
	taken := false
	defer func() { pieces.end(taken) }()
	try := addressTry{s: s, root: root, file: f, ask: func(rel string) { pieces.load(ctx, rel) }}
	began := time.Now()
	src, err := open(&try)
	folderTook := time.Since(began)
	start := try.start
	// The open file counts, not where its link led a moment before.
	if err != nil || start.head == nil || start.rel != try.asked {
		return s.countPlay(f.ID, src), err
	}
	webCtx, stop := context.WithCancel(ctx)
	defer stop()
	answers := make(chan addressAnswer, 1)
	go func() {
		head, err := pieces.start.Start(webCtx, addressProof)
		answers <- addressAnswer{head, err}
	}()
	select {
	case a := <-answers:
		bothTook := time.Since(began)
		if ctx.Err() != nil || grant.Ended() {
			break
		}
		if a.err == nil && !bytes.Equal(a.head, start.head) {
			a.err = webfolder.Different
		}
		var film core.MediaSource
		if a.err == nil {
			film, a.err = s.openInTime(ctx, try.late, webfolder.File{
				Grant: grant, Rel: start.rel, Name: path.Base(f.RelPath), ReleaseID: releaseID, Size: f.Size,
				Start: pieces.start, Tail: pieces.tail, Identity: start.file,
				Open:   func(ctx context.Context) (core.MediaSource, error) { return s.openAgain(ctx, f.ID, releaseID, start) },
				Left:   func(why error) { s.addressFailed(root.ID, use, why) },
				Stayed: func() { s.addressWorked(use) },
			})
		}
		if ctx.Err() != nil || grant.Ended() { // says nothing about the service
			if film != nil {
				_ = film.Close()
			}
			break
		}
		if a.err != nil {
			s.addressFailed(root.ID, use, a.err)
			break
		}
		// A mount may load the whole film for a file that stays open.
		_ = src.Close()
		taken = true
		s.log.Debug("a play reads from the web address of its folder", "root", root.ID,
			"folder_ms", folderTook.Milliseconds(), "both_ms", bothTook.Milliseconds(), "open_ms", time.Since(began).Milliseconds())
		return film, nil
	case <-try.late:
		s.addressFailed(root.ID, use, webfolder.NoAnswer)
	case <-ctx.Done():
	}
	return s.countPlay(f.ID, src), nil
}

// addressPieces are the start and the end of a film, asked for at once.
type addressPieces struct {
	s     *Service
	grant webfolder.Grant
	size  int64

	mu          sync.Mutex
	over        bool
	start, tail *webfolder.Piece
}

// load begins to load, unless the play has gone on without the address before a
// mount that hangs has told where the film is.
func (p *addressPieces) load(ctx context.Context, rel string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.over {
		return
	}
	piece := func(at, n int64) *webfolder.Piece {
		return webfolder.LoadPiece(ctx, at, n, p.size, func(ctx context.Context) (webfolder.Range, error) {
			return p.s.readAddress(ctx, p.grant, rel, at, n)
		})
	}
	start := min(p.size, addressStart)
	p.start = piece(0, start)
	if at := max(start, p.size-addressTail); at < p.size {
		p.tail = piece(at, p.size-at)
	}
}

func (p *addressPieces) end(taken bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.over = true; !taken {
		p.start.Stop()
		p.tail.Stop()
	}
}

// openInTime opens a film at its address, unless that takes too long.
func (s *Service) openInTime(ctx context.Context, late <-chan time.Time, file webfolder.File) (core.MediaSource, error) {
	type opened struct {
		film core.MediaSource
		err  error
	}
	done := make(chan opened, 1)
	opening, stop := context.WithCancel(ctx) // ends with the wait
	defer stop()
	go func() {
		film, err := s.openAddress(opening, file)
		done <- opened{film, err}
	}()
	err := error(webfolder.NoAnswer)
	select {
	case o := <-done:
		return o.film, o.err
	case <-late:
	case <-ctx.Done():
		err = ctx.Err()
	}
	go func() {
		if o := <-done; o.err == nil {
			_ = o.film.Close()
		}
	}()
	return nil, err
}

// addressAnswer is what the address had for a film.
type addressAnswer struct {
	head []byte
	err  error
}

// openAgain opens the folder's file for a play that began with start at the
// address. Its identity can be another one if the folder was mounted anew.
func (s *Service) openAgain(ctx context.Context, id int64, releaseID string, start folderStart) (core.MediaSource, error) {
	src, err := s.openFor(ctx, id, "", releaseID, false)
	if err != nil {
		return nil, err
	}
	file, ok := src.(*singleFileSource)
	if ok {
		// A file system may give the number of a file that is gone to another.
		now, known := core.OpenedFileIdentity(file.file, file.path)
		head := make([]byte, addressProof)
		_, err := file.ReadAt(head, 0)
		ok = known && err == nil && now.Size == start.file.Size && now.MtimeNS == start.file.MtimeNS && bytes.Equal(head, start.head)
	}
	if !ok {
		_ = src.Close()
		return nil, core.ErrSourceUnavailable
	}
	return s.countPlay(id, src), nil
}

// folderStart is what the address has to match. head is nil if there is nothing
// to compare with.
type folderStart struct {
	head []byte
	file core.FileIdentity
	rel  string // below the address
}

// after reads the start of the folder's open file, which a play reads first
// anyway. A file that isn't the one in the library any more has none.
func (t *addressTry) after(ctx context.Context, src core.MediaSource) {
	single, ok := src.(*singleFileSource)
	if !ok {
		return
	}
	identity, ok := core.OpenedFileIdentity(single.file, single.path)
	if !ok || identity.Size != t.file.Size || identity.MtimeNS != t.file.ModTime.UnixNano() {
		return
	}
	place, ok := t.s.openPlace(ctx, t.root, t.resolving, single.file, single.path)
	if !ok {
		return
	}
	head := make([]byte, addressProof)
	if _, err := io.ReadFull(io.NewSectionReader(single.file, 0, addressProof), head); err != nil {
		return
	}
	t.start = folderStart{head, identity, place.rel}
}

// countPlay counts a play that has the film open in the folder until it ends.
func (s *Service) countPlay(id int64, src core.MediaSource) core.MediaSource {
	file, ok := src.(*singleFileSource)
	if !ok || file == nil {
		return src
	}
	u := &s.addresses
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.plays == nil {
		u.plays = make(map[int64]int)
	}
	u.plays[id]++
	file.closed = sync.OnceFunc(func() {
		u.mu.Lock()
		defer u.mu.Unlock()
		if u.plays[id]--; u.plays[id] <= 0 {
			delete(u.plays, id)
		}
	})
	return src
}

// OpenPlayGUID opens a film for a play. If its folder has a web address the film
// may come from there.
func (s *Service) OpenPlayGUID(ctx context.Context, guid, releaseID string) (core.MediaSource, error) {
	id, ok := ParseGUID(guid)
	if !ok {
		return nil, core.ErrNotAvailable
	}
	return s.openFor(ctx, id, guid, releaseID, !core.FolderOnly(ctx))
}
