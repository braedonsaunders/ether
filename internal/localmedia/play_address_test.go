package localmedia

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/datafs"
	"github.com/braedonsaunders/ether/internal/webfolder"
)

// fakeFilm is a film at the address of a folder.
type fakeFilm struct {
	core.MediaSource
	file   webfolder.File
	left   bool // before the end
	closed atomic.Int64
}

func (f *fakeFilm) Close() error {
	f.closed.Add(1)
	if !f.left {
		f.file.Stayed()
	}
	return nil
}
func (f *fakeFilm) ReleaseID() string               { return f.file.ReleaseID }
func (f *fakeFilm) FileIdentity() core.FileIdentity { return f.file.Identity }
func (f *fakeFilm) AddressEnded() bool              { return f.file.Grant.Ended() }
func (f *fakeFilm) FolderFile() core.MediaSource    { return nil }
func (f *fakeFilm) LeaveAddress()                   {}
func (f *fakeFilm) ReadsAddress() bool              { return true }
func (f *fakeFilm) OpenFile(ctx context.Context) (core.MediaSource, error) {
	return f.file.Open(ctx)
}

// playRig is a folder with an address and one film, and a service that answers
// as the test says.
type playRig struct {
	*addressRig
	target  string
	guid    string
	now     time.Time
	head    func(context.Context) ([]byte, int64, error)
	refuse  error // instead of opening
	service atomic.Int64
	opened  atomic.Int64
}

func rangeOf(part []byte, size int64) webfolder.Range {
	return webfolder.Range{Body: io.NopCloser(bytes.NewReader(part)), Length: int64(len(part)), Size: size}
}

var theFilm = bytes.Repeat([]byte("film"), 1<<15)

func newPlayRig(t *testing.T) *playRig {
	const film = "movies/Film (1999).mkv"
	r := &playRig{addressRig: newAddressRig(t, film, true), now: time.Now()}
	r.target = filepath.Join(r.mount, filepath.FromSlash(film))
	r.svc.addressLate = func() <-chan time.Time { return nil } // the address decides, not the clock
	r.svc.now = func() time.Time { return r.now }
	r.answers()
	r.svc.readAddress = func(ctx context.Context, _ webfolder.Grant, _ string, off, n int64) (webfolder.Range, error) {
		if off > 0 {
			return rangeOf(theFilm[off:][:n], int64(len(theFilm))), nil
		}
		r.service.Add(1)
		head, size, err := r.head(ctx)
		return rangeOf(head[:min(int(n), len(head))], size), err
	}
	r.svc.openAddress = func(_ context.Context, file webfolder.File) (core.MediaSource, error) {
		r.opened.Add(1)
		return &fakeFilm{file: file}, r.refuse
	}
	if _, err := r.db.Exec(`UPDATE local_files SET match_state='matched', match_kind='movie', tmdb=603`); err != nil {
		t.Fatal(err)
	}
	releases, err := r.svc.LocalReleases(t.Context(), TitleIdentity{TMDB: 603}, -1, 0)
	if err != nil || len(releases) != 1 {
		t.Fatalf("releases: %v, %v", releases, err)
	}
	r.guid = releases[0].GUID
	if code, body := r.post("/address", `{"url":"`+r.at+`","user":"me","password":"`+addressPassword+`"}`); code != 200 {
		t.Fatalf("address: %d %s", code, body)
	}
	return r
}

func (r *playRig) answers() {
	r.head = func(context.Context) ([]byte, int64, error) { return theFilm, int64(len(theFilm)), nil }
}

func (r *playRig) play(ctx context.Context) core.MediaSource {
	r.Helper()
	src, err := r.svc.OpenPlayGUID(ctx, r.guid, ReleaseIDFor(r.guid))
	if err != nil {
		r.Fatal(err)
	}
	return src
}

// plays opens the film and says whether it came from the address, and how often
// the service was asked for it.
func (r *playRig) plays(ctx context.Context) (address bool, asked int64) {
	r.Helper()
	before := r.service.Load()
	src := r.play(ctx)
	_, address = src.(*fakeFilm)
	if err := src.Close(); err != nil {
		r.Error(err)
	}
	return address, r.service.Load() - before
}

// openOnMount reports whether this process has the film's file open.
func (r *playRig) openOnMount() bool {
	r.Helper()
	if runtime.GOOS != "linux" {
		return false
	}
	open, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		r.Fatal(err)
	}
	for _, fd := range open {
		if to, _ := os.Readlink("/proc/self/fd/" + fd.Name()); to == r.target {
			return true
		}
	}
	return false
}

func TestPlayComesFromTheAddressOfTheFolder(t *testing.T) {
	r := newPlayRig(t)
	mount, err := r.svc.OpenSourceGUID(t.Context(), r.guid, ReleaseIDFor(r.guid))
	if err != nil {
		t.Fatal(err)
	}
	if !r.openOnMount() && runtime.GOOS == "linux" {
		t.Fatal("the test doesn't see an open file")
	}
	revision := func(src core.MediaSource) string {
		return core.SourceRevision(&core.PlaySession{Key: 9, Source: src})
	}
	want := revision(mount)
	_ = mount.Close()

	src := r.play(t.Context())
	film, ok := src.(*fakeFilm)
	if !ok {
		t.Fatalf("the play reads %T", src)
	}
	defer src.Close()
	if r.openOnMount() {
		t.Error("the file stays open on the mount")
	}
	if got := revision(src); got == "" || got != want {
		t.Errorf("revision %q, from the mount %q", got, want)
	}
	link, _ := film.file.Grant.File(film.file.Rel)
	if link != "http://nas:9999/dav/movies/Film%20%281999%29.mkv" || !film.file.Grant.HasLogin() || film.file.Name != "Film (1999).mkv" ||
		film.file.Size != int64(len(theFilm)) || film.file.Identity.MtimeNS == 0 || film.file.Start.Here(0) != int64(len(theFilm)) || film.file.ReleaseID != ReleaseIDFor(r.guid) {
		t.Errorf("asked for %s as %+v", link, film.file)
	}
}

func TestPlayComesFromTheFolder(t *testing.T) {
	other, size := append([]byte("another"), theFilm...), int64(len(theFilm))
	answer := func(head []byte, size int64, err error) func(*playRig) {
		return func(r *playRig) {
			r.head = func(context.Context) ([]byte, int64, error) { return head, size, err }
		}
	}
	for name, tc := range map[string]struct {
		change func(*playRig)
		ctx    func(context.Context) context.Context
		asked  int64
		opens  bool
	}{
		"another film":            {change: answer(other, size, nil), asked: 1},
		"another size":            {change: answer(theFilm, size+1, nil), asked: 1},
		"a short answer":          {change: answer(theFilm[:100], size, nil), asked: 1},
		"no answer":               {change: answer(nil, 0, webfolder.NoAnswer), asked: 1},
		"doesn't open":            {change: func(r *playRig) { r.refuse = webfolder.NoAnswer }, asked: 1, opens: true},
		"nothing is kept on disk": {change: func(r *playRig) { r.svc.addressUsable = func() bool { return false } }},
		"no address": {change: func(r *playRig) {
			if code, body := r.post("/address", `{"url":""}`); code != 200 {
				r.Fatalf("remove: %d %s", code, body)
			}
		}},
		"asked for the folder": {ctx: core.WithFolderOnly},
		"nobody watches":       {ctx: core.WithUnattendedMedia},
		"an analysis":          {ctx: core.WithBackgroundAnalysis},
		"a check":              {ctx: func(ctx context.Context) context.Context { return core.WithBackgroundBudget(ctx, nil) }},
	} {
		t.Run(name, func(t *testing.T) {
			r := newPlayRig(t)
			if tc.change != nil {
				tc.change(r)
			}
			ctx := t.Context()
			if tc.ctx != nil {
				ctx = tc.ctx(ctx)
			}
			src := r.play(ctx)
			defer src.Close()
			if _, ok := src.(core.LocalFileSource); !ok {
				t.Fatalf("the play reads %T", src)
			}
			got := make([]byte, 100)
			if _, err := src.ReadAt(got, 5000); err != nil || !bytes.Equal(got, theFilm[5000:5100]) {
				t.Errorf("read: %v", err)
			}
			if asked := r.service.Load(); asked != tc.asked {
				t.Errorf("the service was asked %d times, want %d", asked, tc.asked)
			}
			if opened := r.opened.Load() > 0; opened != tc.opens {
				t.Errorf("a film without a proof was opened: %v", opened)
			}
			if strings.Contains(r.logs.String(), addressPassword) {
				t.Error("the login is in the log")
			}
		})
	}
}

// A service that doesn't answer gets no more than its time.
func TestPlayDoesNotWaitForTheAddress(t *testing.T) {
	r := newPlayRig(t)
	asked := make(chan time.Time)
	r.svc.addressLate = func() <-chan time.Time { return asked }
	stopped := make(chan struct{})
	r.head = func(ctx context.Context) ([]byte, int64, error) {
		close(asked)
		<-ctx.Done()
		close(stopped)
		return nil, 0, ctx.Err()
	}
	src := r.play(t.Context())
	if _, ok := src.(core.LocalFileSource); !ok {
		t.Errorf("the play reads %T", src)
	}
	<-stopped
	_ = src.Close()
	if addressWait > 2500*time.Millisecond {
		t.Errorf("a play may wait %v", addressWait)
	}
}

// The setting can change, and the time can run out, while the film opens at its
// address. The folder's file stays open for that, and the late film is closed.
func TestPlayDoesNotTakeALateFilm(t *testing.T) {
	for _, what := range []string{"changed", "late", "left"} {
		t.Run(what, func(t *testing.T) {
			r := newPlayRig(t)
			late := make(chan time.Time, 1)
			r.svc.addressLate = func() <-chan time.Time { return late }
			ctx, leave := context.WithCancel(t.Context())
			defer leave()
			film := &fakeFilm{}
			opens, open := make(chan struct{}), r.svc.openAddress
			r.svc.openAddress = func(ctx context.Context, file webfolder.File) (core.MediaSource, error) {
				film.file, film.left = file, true
				switch what {
				case "changed":
					if err := r.svc.SetAddress(t.Context(), r.root.ID, webfolder.Address{}); err != nil {
						t.Error(err)
					}
					return film, nil
				case "late":
					late <- time.Now()
				case "left":
					leave()
				}
				<-ctx.Done() // the opening ends with the wait for it
				<-opens
				return film, nil
			}
			src := r.play(ctx)
			if _, ok := src.(core.LocalFileSource); !ok {
				t.Fatalf("the play reads %T", src)
			}
			if _, err := src.ReadAt(make([]byte, 100), 5000); err != nil {
				t.Errorf("the folder's file: %v", err)
			}
			close(opens)
			for film.closed.Load() == 0 {
				runtime.Gosched()
			}
			_ = src.Close()
			if failed := strings.Contains(r.logs.String(), "a play reads from the folder"); failed != (what == "late") {
				t.Errorf("counted as a failure: %v", failed)
			}
			r.svc.openAddress = open
		})
	}
}

func TestPlayFailsAsBeforeWithoutTheFile(t *testing.T) {
	r := newPlayRig(t)
	if err := os.Remove(r.target); err != nil {
		t.Fatal(err)
	}
	_, want := r.svc.OpenSourceGUID(t.Context(), r.guid, ReleaseIDFor(r.guid))
	src, err := r.svc.OpenPlayGUID(t.Context(), r.guid, ReleaseIDFor(r.guid))
	if err == nil || want == nil || err.Error() != want.Error() || src != nil {
		t.Errorf("%T, %v, from the folder %v", src, err, want)
	}
}

// A changed file is not the one the address would be asked for.
func TestPlayOfAChangedFileComesFromTheFolder(t *testing.T) {
	r := newPlayRig(t)
	if err := os.Chtimes(r.target, r.now, r.now); err != nil {
		t.Fatal(err)
	}
	src, err := r.svc.OpenPlayGUID(t.Context(), r.guid, ReleaseIDFor(r.guid))
	if _, ok := src.(*fakeFilm); ok {
		t.Errorf("the changed file was read from the address")
	}
	if err == nil {
		_ = src.Close()
	}
}

// The address is asked at once, while the folder's file is still being opened. If
// its link turns to another film in between, the open file is right.
func TestPlayWithATurnedLinkComesFromTheFolder(t *testing.T) {
	r := newPlayRig(t)
	var calls atomic.Int64
	r.svc.mountOf = func(string) datafs.Mount {
		return datafs.Mount{Type: "fuse.rclone", Root: "/" + strconv.FormatInt(calls.Add(1), 10), Point: r.mount}
	}
	first := r.service.Load()
	for i := range int64(addressFailures + 1) {
		if address, _ := r.plays(t.Context()); address {
			t.Error("the film came from the address")
		}
		for r.service.Load() <= first+i { // nobody waits for this answer
			runtime.Gosched()
		}
		if asked := r.service.Load() - first; asked != i+1 {
			t.Errorf("asked %d times in %d plays", asked, i+1)
		}
	}
}

// A login that the owner takes away while the mount wakes up is not sent.
func TestPlayDoesNotUseARemovedAddress(t *testing.T) {
	r := newPlayRig(t)
	var once sync.Once
	r.svc.mountOf = func(string) datafs.Mount {
		once.Do(func() {
			if err := r.svc.SetAddress(t.Context(), r.root.ID, webfolder.Address{}); err != nil {
				t.Error(err)
			}
		})
		return datafs.Mount{Type: "fuse.rclone", Root: "/", Point: r.mount}
	}
	if address, _ := r.plays(t.Context()); address {
		t.Error("the film came from an address that was removed")
	}
}

func TestAddressRestsAfterThreeFailures(t *testing.T) {
	r := newPlayRig(t)
	fails := func() {
		r.head = func(context.Context) ([]byte, int64, error) { return nil, 0, webfolder.NoAnswer }
	}
	step := func(what string, address bool, asked int64) {
		t.Helper()
		if a, n := r.plays(t.Context()); a != address || n != asked {
			t.Errorf("%s: from the address %v, asked %d times", what, a, n)
		}
	}
	fails()
	step("first failure", false, 1)
	step("second", false, 1)
	r.answers()
	step("a good play between", true, 1)
	fails()
	step("first again", false, 1)
	step("second again", false, 1)

	// Somebody who leaves says nothing about the service.
	gone, leave := context.WithCancel(t.Context())
	r.head = func(ctx context.Context) ([]byte, int64, error) { leave(); return nil, 0, ctx.Err() }
	if src, err := r.svc.OpenPlayGUID(gone, r.guid, ReleaseIDFor(r.guid)); err == nil {
		_ = src.Close()
	} else if !errors.Is(err, context.Canceled) {
		t.Error(err)
	}

	fails()
	step("third", false, 1)
	r.answers()
	step("at rest", false, 0)
	r.now = r.now.Add(addressRest - time.Second)
	step("still at rest", false, 0)
	r.now = r.now.Add(time.Second)
	step("after the rest", true, 1)

	fails()
	for range addressFailures {
		_, _ = r.plays(t.Context())
	}
	r.answers()
	if code, body := r.post("/address", `{"url":"`+r.at+`","user":"other","password":"`+addressPassword+`"}`); code != 200 {
		t.Fatalf("address: %d %s", code, body)
	}
	step("with a new address", true, 1)
}

// The film would be loaded twice if one viewer read it through the mount and
// another from the address.
func TestSecondPlayStaysOnTheMount(t *testing.T) {
	r := newPlayRig(t)
	r.refuse = webfolder.NoAnswer
	first, second := r.play(t.Context()), r.play(t.Context())
	r.refuse = nil
	if a, n := r.plays(t.Context()); a || n != 0 {
		t.Errorf("beside two plays: from the address %v, asked %d times", a, n)
	}
	_ = first.Close()
	_ = first.Close()
	if a, _ := r.plays(t.Context()); a {
		t.Error("beside one play the film came from the address")
	}
	_ = second.Close()
	if a, _ := r.plays(t.Context()); !a {
		t.Error("after the plays the film came from the mount")
	}
}

// A play that has read the folder's old setting doesn't bring it back.
func TestAddressIsTheOneStoredNow(t *testing.T) {
	r := newPlayRig(t)
	old, err := r.svc.GetRoot(t.Context(), r.root.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, grant, ok := r.svc.addressFor(t.Context(), old, 1)
	if !ok || grant.URL() != r.at || grant.Ended() {
		t.Fatalf("%v, %q", ok, grant.URL())
	}
	if err := r.svc.SetAddress(t.Context(), r.root.ID, webfolder.Address{}); err != nil {
		t.Fatal(err)
	}
	if !grant.Ended() {
		t.Error("the old setting is still good")
	}
	if _, grant, ok := r.svc.addressFor(t.Context(), old, 1); ok {
		t.Errorf("the removed address came back: %q", grant.URL())
	}
	next, err := webfolder.Parse("http://nas:9999/dav", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.svc.SetAddress(t.Context(), r.root.ID, next); err != nil {
		t.Fatal(err)
	}
	if _, again, ok := r.svc.addressFor(t.Context(), old, 1); !ok || again.HasLogin() || again.Number == grant.Number {
		t.Errorf("after a change: %v, login %v, number %d as before", ok, again.HasLogin(), again.Number)
	}
}

// The folder's file can be looked at beside a play from the address, but only if
// it is still the same film.
func TestPlayFromTheAddressOpensItsFile(t *testing.T) {
	r := newPlayRig(t)
	film, ok := r.play(t.Context()).(*fakeFilm)
	if !ok {
		t.Fatal("the play reads from the folder")
	}
	again := func(what string, same bool) {
		t.Helper()
		err := core.InFolder(t.Context(), film, func(src core.MediaSource) error {
			got := make([]byte, 100)
			if _, err := src.ReadAt(got, 5000); err != nil || !bytes.Equal(got, theFilm[5000:5100]) || !core.ReadsOwnFile(src.ReleaseID(), src) {
				t.Errorf("%s: %T, %v", what, src, err)
			}
			return nil
		})
		if (err == nil) != same {
			t.Errorf("%s: %v", what, err)
		}
		if r.openOnMount() {
			t.Errorf("%s: a file stays open", what)
		}
	}
	replace := func(body []byte, at time.Time) {
		t.Helper()
		next := r.target + ".next"
		if err := errors.Join(os.WriteFile(next, body, 0o600), os.Chtimes(next, at, at), os.Rename(next, r.target)); err != nil {
			t.Fatal(err)
		}
	}
	info, err := os.Stat(r.target)
	if err != nil {
		t.Fatal(err)
	}
	again("the same file", true)
	replace(theFilm, info.ModTime())
	again("mounted anew", true)
	replace(bytes.Repeat([]byte("mlif"), 1<<15), info.ModTime())
	again("another film of the same size and time", false)
	replace(theFilm, r.now)
	again("changed since", false)
	replace(theFilm, info.ModTime())

	for range addressFailures { // it opens well, and is slow in the middle
		film = r.play(t.Context()).(*fakeFilm)
		film.left = true
		film.file.Left(errors.New("slow"))
		_ = film.Close()
	}
	before := r.service.Load()
	if address, _ := r.plays(t.Context()); address || r.service.Load() != before {
		t.Error("the address gets no rest from the plays that had to leave it")
	}
	if !strings.Contains(r.logs.String(), "a play reads from the folder") {
		t.Error("nobody is told")
	}
}

// Somebody who joins later reads through the folder, like the play that went
// back to it.
func TestPlayJoinsTheOneThatWentBack(t *testing.T) {
	r := newPlayRig(t)
	film, ok := r.play(t.Context()).(*fakeFilm)
	if !ok {
		t.Fatal("the play reads from the folder")
	}
	back, err := film.file.Open(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if address, asked := r.plays(t.Context()); address || asked != 0 {
		t.Errorf("from the address %v, asked %d times", address, asked)
	}
	_ = back.Close()
	if address, _ := r.plays(t.Context()); !address {
		t.Error("the address isn't used again")
	}
}

// slowRest gives the first 64 KiB of a part at once.
type slowRest struct {
	io.Reader
	waits chan struct{}
	given int
}

func (s *slowRest) Close() error { return nil }
func (s *slowRest) Read(p []byte) (int, error) {
	if s.given >= addressProof {
		<-s.waits
	}
	n, err := s.Reader.Read(p[:min(len(p), 16<<10)])
	s.given += n
	return n, err
}

// A film's start and end are asked for together with the proof. If the play then
// comes from the folder, the end isn't loaded any further.
func TestPlayAsksForTheEndsOfTheFilm(t *testing.T) {
	r := newPlayRig(t)
	film := bytes.Repeat([]byte("a longer film..."), 5<<16) // 5 MiB
	was, err := os.Stat(r.target)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.WriteFile(r.target, film, 0o600), os.Chtimes(r.target, was.ModTime(), was.ModTime())); err != nil {
		t.Fatal(err)
	}
	if _, err := r.db.Exec(`UPDATE local_files SET size=?`, len(film)); err != nil {
		t.Fatal(err)
	}
	releases, err := r.svc.LocalReleases(t.Context(), TitleIdentity{TMDB: 603}, -1, 0)
	if err != nil || len(releases) != 1 {
		t.Fatalf("releases: %v, %v", releases, err)
	}
	r.guid = releases[0].GUID
	size, rest := int64(len(film)), make(chan struct{})
	r.svc.readAddress = func(_ context.Context, _ webfolder.Grant, _ string, off, n int64) (webfolder.Range, error) {
		part := rangeOf(film[off:][:n], size)
		if off == 0 { // the proof doesn't wait for the rest of the start
			part.Body = &slowRest{Reader: part.Body, waits: rest}
		}
		return part, nil
	}
	src, ok := r.play(t.Context()).(*fakeFilm)
	if !ok {
		t.Fatal("the film didn't come from the address")
	}
	if !src.file.Start.Loading() {
		t.Error("the play waited for the whole start")
	}
	close(rest)
	src.file.Start.Wait()
	src.file.Tail.Wait()
	if start, end := src.file.Start.Here(0), src.file.Tail.Here(size-addressTail); start != addressStart || end != addressTail {
		t.Errorf("%d bytes of the start, %d of the end", start, end)
	}
	_ = src.Close()

	r.svc.readAddress = func(_ context.Context, _ webfolder.Grant, _ string, off, n int64) (webfolder.Range, error) {
		if off == 0 {
			return rangeOf(film[:n], size), nil
		}
		return rangeOf(film[off:][:n], size+1), nil // the end of a larger film
	}
	if src, ok = r.play(t.Context()).(*fakeFilm); !ok {
		t.Fatal("the film didn't come from the address")
	}
	src.file.Tail.Wait()
	if from, to := src.file.Tail.Span(); from != to {
		t.Errorf("%d bytes are from the end of another film", to-from)
	}
	_ = src.Close()

	stopped := make(chan error, 1)
	r.svc.readAddress = func(ctx context.Context, _ webfolder.Grant, _ string, off, n int64) (webfolder.Range, error) {
		if off == 0 {
			return rangeOf(make([]byte, n), size), nil // another film
		}
		<-ctx.Done()
		stopped <- ctx.Err()
		return webfolder.Range{}, ctx.Err()
	}
	folder := r.play(t.Context())
	if _, ok := folder.(*fakeFilm); ok {
		t.Error("another film was taken")
	}
	_ = folder.Close()
	if err := <-stopped; !errors.Is(err, context.Canceled) {
		t.Errorf("the end: %v", err)
	}
}
