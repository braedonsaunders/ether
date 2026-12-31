package localmedia

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/webfolder"
)

// A folder on a mounted cloud drive can have the web address of the service
// behind the mount. It stands for the folder at the top of the mount, also when
// the library only holds links into it.

// addressProof is how much of a film's start must be the same both ways.
const addressProof = 64 << 10

// addressTestLimit is for a whole test. The mount may have to wake up.
const addressTestLimit = 20 * time.Second

// errAddressBusy is a test beside another one of the same folder.
var errAddressBusy = errors.New("the web address of this folder is being tested")

// errAddressChanged is a change of an address that isn't the stored one any more.
var errAddressChanged = errors.New("the web address of this folder has changed")

func addressSeal(id int64) string { return fmt.Sprintf("local-folder-address/%d", id) }

// address is the web address of root with its login; none if it has none, or
// if it was sealed with a key that this server no longer has.
func (s *Service) address(root Root) webfolder.Address {
	if root.address == "" || s.unseal == nil {
		return webfolder.Address{}
	}
	raw, err := s.unseal(addressSeal(root.ID), root.address)
	if err != nil {
		s.log.Warn("the web address of a folder cannot be read; enter it again", "root", root.ID)
		return webfolder.Address{}
	}
	a, err := webfolder.FromSecret(raw)
	if err != nil {
		return webfolder.Address{}
	}
	return a
}

func (s *Service) showAddress(root *Root) {
	a := s.address(*root)
	root.Address, root.AddressLogin = a.URL(), a.HasLogin()
}

// SetAddress stores the web address of the service behind a folder. The zero
// value removes it.
func (s *Service) SetAddress(ctx context.Context, id int64, a webfolder.Address) error {
	return s.replaceAddress(ctx, id, a, nil)
}

// replaceAddress is SetAddress for an address with the login of the stored one.
// If something else is stored by now, nothing changes: the owner may have taken
// that login away.
func (s *Service) replaceAddress(ctx context.Context, id int64, a webfolder.Address, old *string) error {
	sealed := ""
	if a.Set() {
		if s.seal == nil {
			return core.ErrNotAvailable
		}
		var err error
		if sealed, err = s.seal(addressSeal(id), a.Secret()); err != nil {
			return err
		}
	}
	query, args := `UPDATE local_roots SET address=?, updated_at=? WHERE id=?`, []any{sealed, s.now().Unix(), id}
	if old != nil {
		query, args = query+` AND address=?`, append(args, *old)
	}
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if old != nil {
			return errAddressChanged
		}
		return ErrNotFound
	}
	s.endAddress(id)
	return nil
}

// addressPlace is where a file is below the folder that an address stands for.
type addressPlace struct {
	rel    string
	top    string // that folder, or the part of it that is mounted
	inside string // which part, "" is all
	sure   bool   // the mount says where its top is
}

// addressPlace finds the place of a file by its real path. The top of its mount
// counts; a mount that doesn't tell leaves the folder that the library's links
// lead to, else the library folder.
func (s *Service) addressPlace(ctx context.Context, root Root, resolved string) (addressPlace, bool) {
	if m := s.mountOf(resolved); m.Service() {
		if rel, ok := below(m.Point, resolved); ok {
			// A bind mount can show a folder of the service's as its top.
			return addressPlace{rel: strings.TrimPrefix(path.Join(m.Root, rel), "/"), top: m.Point, inside: strings.TrimSuffix(path.Join("/", m.Root), "/"), sure: true}, true
		}
	}
	folders := []string{root.LinkMount}
	if s.linkPaths != nil {
		folders = append(folders, s.linkPaths(ctx, root.Path).Mounts...)
	}
	folders = append(folders, root.Path)
	// By name first: a look at a folder can hang with its mount.
	for _, find := range []func(string) (string, error){func(folder string) (string, error) { return folder, nil }, filepath.EvalSymlinks} {
		for _, folder := range folders {
			if folder == "" {
				continue
			}
			if real, err := find(folder); err == nil {
				if rel, ok := below(real, resolved); ok {
					return addressPlace{rel: rel, top: folder}, true
				}
			}
		}
	}
	return addressPlace{}, false
}

func below(folder, file string) (string, bool) {
	rel, err := filepath.Rel(folder, file)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

// AddressTest is what comparing one film both ways found.
type AddressTest struct {
	OK     bool              `json:"ok"`
	Millis int64             `json:"ms,omitempty"`
	Reason webfolder.Failure `json:"reason,omitempty"`
	Folder string            `json:"folder,omitempty"` // where the mount is; the address must stand for its top
	Inside string            `json:"inside,omitempty"` // the folder of the service that is there, if not the top
	URL    string            `json:"url,omitempty"`    // what was asked for, without the login
}

// addressTestOf is the test of a film at its place, before the answer.
func addressTestOf(a webfolder.Grant, place addressPlace) AddressTest {
	link, _ := a.File(place.rel)
	return AddressTest{Folder: place.top, Inside: place.inside, URL: link}
}

const (
	addressNoFilm webfolder.Failure = "no_film" // nothing in the folder to compare
	addressFolder webfolder.Failure = "folder"  // the folder itself doesn't answer
)

type addressSample struct {
	place addressPlace
	size  int64
	head  []byte
}

// TestAddress compares one film of the folder with what the address has. A
// folder has one test at a time, until a mount that hangs lets go of it.
func (s *Service) TestAddress(ctx context.Context, id int64, a webfolder.Grant) (AddressTest, error) {
	if s.readAddress == nil {
		return AddressTest{}, core.ErrNotAvailable
	}
	root, err := s.GetRoot(ctx, id)
	if err != nil {
		return AddressTest{}, err
	}
	if _, busy := s.addressTests.LoadOrStore(id, true); busy {
		return AddressTest{}, errAddressBusy
	}
	var asked atomic.Pointer[AddressTest]
	out, err := withinLimit(ctx, addressTestLimit, func(ctx context.Context) (AddressTest, error) {
		defer s.addressTests.Delete(id)
		film, err := s.addressSample(ctx, root)
		if reason, ok := errors.AsType[webfolder.Failure](err); ok {
			return AddressTest{Reason: reason}, nil
		} else if err != nil {
			return AddressTest{Reason: addressFolder}, nil
		}
		asks := addressTestOf(a, film.place)
		asked.Store(&asks)
		return s.sameFilm(ctx, a, film), nil
	})
	if ctx.Err() != nil {
		return AddressTest{}, ctx.Err()
	}
	if err != nil { // out of time
		if test := asked.Load(); test != nil {
			out = *test
			out.Reason = webfolder.NoAnswer
			return out, nil
		}
		return AddressTest{Reason: addressFolder}, nil
	}
	return out, nil
}

// addressSample reads the start of a film on the mount, one whose mount tells
// its top if there is one.
func (s *Service) addressSample(ctx context.Context, root Root) (addressSample, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM local_files
		WHERE root_id=? AND kind=? AND missing_since=0 AND unreadable=0 AND size>=?
		LIMIT 50`, root.ID, int(KindVideo), addressProof)
	if err != nil {
		return addressSample{}, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return addressSample{}, err
		}
		ids = append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return addressSample{}, err
	}
	resolve := s.ownResolver(ctx, root)
	var sure, unsure []string
	var failed error = addressNoFilm
	for _, id := range ids {
		if ctx.Err() != nil {
			return addressSample{}, ctx.Err()
		}
		full, _, _, err := s.libraryFilePath(ctx, id)
		if err != nil {
			failed = addressFolder
			continue
		}
		resolved, err := resolve(full)
		if err != nil {
			failed = addressFolder
			continue
		}
		place, ok := s.addressPlace(ctx, root, resolved)
		if !ok {
			continue
		}
		if place.sure {
			sure = append(sure, full)
		} else {
			unsure = append(unsure, full)
		}
		if len(sure) == 3 {
			break
		}
	}
	open := s.fileOpener(ctx, root)
	for _, full := range append(sure, unsure...) {
		film, err := s.openSample(ctx, root, resolve, open, full)
		if err == nil {
			return film, nil
		}
		if failed = addressFolder; ctx.Err() != nil {
			return addressSample{}, ctx.Err()
		}
	}
	return addressSample{}, failed
}

// openSample reads the start of a film. Its place is that of the open file, so
// a link that turns to another film meanwhile can't mix up the two.
func (s *Service) openSample(ctx context.Context, root Root, resolve func(string) (string, error), open func(string) (*os.File, error), full string) (addressSample, error) {
	f, err := open(full)
	if err != nil {
		return addressSample{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return addressSample{}, err
	}
	place, ok := s.openPlace(ctx, root, resolve, f, full)
	if !ok || !info.Mode().IsRegular() || info.Size() < addressProof {
		return addressSample{}, core.ErrNotAvailable
	}
	head := make([]byte, addressProof)
	_, err = io.ReadFull(io.NewSectionReader(f, 0, addressProof), head)
	return addressSample{place: place, size: info.Size(), head: head}, err
}

// openPlace is the addressPlace of an open file.
func (s *Service) openPlace(ctx context.Context, root Root, resolve func(string) (string, error), f *os.File, full string) (addressPlace, bool) {
	resolved, err := resolve(full)
	if err != nil {
		return addressPlace{}, false
	}
	opened, err := f.Stat()
	if err != nil {
		return addressPlace{}, false
	}
	if named, err := os.Lstat(resolved); err != nil || !os.SameFile(opened, named) {
		return addressPlace{}, false
	}
	return s.addressPlace(ctx, root, resolved)
}

func (s *Service) sameFilm(ctx context.Context, a webfolder.Grant, film addressSample) AddressTest {
	out := addressTestOf(a, film.place)
	began := time.Now()
	var err error = webfolder.Changed // while the mount woke up
	if !a.Ended() {
		var head []byte
		var size int64
		head, size, err = s.addressStart(ctx, a, film.place.rel, len(film.head))
		if a.Ended() {
			err = webfolder.Changed
		} else if err == nil && (size != film.size || !bytes.Equal(head, film.head)) {
			err = webfolder.Different
		}
	}
	if err == nil {
		out.OK, out.Millis = true, max(1, time.Since(began).Milliseconds())
		return out
	}
	out.Reason = webfolder.Broken
	if reason, ok := errors.AsType[webfolder.Failure](err); ok {
		out.Reason = reason
	}
	return out
}

// addressStart is the first n bytes of a file at its address, and the file's size.
func (s *Service) addressStart(ctx context.Context, a webfolder.Grant, rel string, n int) ([]byte, int64, error) {
	part, err := s.readAddress(ctx, a, rel, 0, int64(n))
	if err != nil {
		return nil, 0, err
	}
	defer part.Body.Close()
	head := make([]byte, n)
	if _, err := io.ReadFull(part.Body, head); err != nil {
		return nil, part.Size, webfolder.NoAnswer
	}
	return head, part.Size, nil
}

// withinLimit gives up on work that hangs with a mount. The work itself ends
// when the mount lets it.
func withinLimit[T any](ctx context.Context, limit time.Duration, work func(context.Context) (T, error)) (T, error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	type result struct {
		value T
		err   error
	}
	done := make(chan result, 1)
	go func() {
		defer cancel()
		value, err := work(ctx)
		done <- result{value, err}
	}()
	select {
	case r := <-done:
		return r.value, r.err
	case <-ctx.Done():
		// The work may have ended just now.
		select {
		case r := <-done:
			return r.value, r.err
		default:
		}
		var none T
		return none, ctx.Err()
	}
}
