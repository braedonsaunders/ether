package localmedia

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/datafs"
	"github.com/braedonsaunders/ether/internal/localmedia/scan"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/webfolder"
)

const addressPassword = "correct-horse-battery"

// addressRig is a library of links into a mounted drive, and a service that has
// the drive's files at one address.
type addressRig struct {
	*testing.T
	db      *sql.DB
	svc     *Service
	runner  *Runner
	root    Root
	mount   string
	mounted datafs.Mount
	at      string // where the service has the drive's top
	logs    bytes.Buffer
	asked   []string
	login   []bool
	other   bool // the service has other bytes
	guest   bool // the request isn't the owner's
}

func newAddressRig(t *testing.T, film string, linked bool) *addressRig {
	r := &addressRig{T: t, db: store.OpenTest(t), at: "http://nas:9999/dav"}
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r.mount = filepath.Join(base, "drive")
	library := r.mount
	target := filepath.Join(r.mount, filepath.FromSlash(film))
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	body := bytes.Repeat([]byte("film"), 1<<15)
	old := time.Now().Add(-72 * time.Hour)
	if err := errors.Join(os.WriteFile(target, body, 0o600), os.Chtimes(target, old, old)); err != nil {
		t.Fatal(err)
	}
	if linked {
		library = filepath.Join(base, "library")
		if err := os.MkdirAll(library, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(library, "Film (1999).mkv")); err != nil {
			t.Skipf("no links here: %v", err)
		}
	}
	r.svc, err = New(r.db, Options{
		Logger: slog.New(slog.NewJSONHandler(&r.logs, nil)),
		Seal: func(name string, plain []byte) (string, error) {
			return "sealed:" + name + ":" + base64.StdEncoding.EncodeToString(plain), nil
		},
		Unseal: func(name, sealed string) ([]byte, error) {
			raw, ok := strings.CutPrefix(sealed, "sealed:"+name+":")
			if !ok {
				return nil, errors.New("another key")
			}
			return base64.StdEncoding.DecodeString(raw)
		},
		ReadAddress: func(_ context.Context, a webfolder.Grant, rel string, _, n int64) (webfolder.Range, error) {
			link, ok := a.File(rel)
			if !ok {
				t.Errorf("no link for %q", rel)
			}
			r.asked, r.login = append(r.asked, link), append(r.login, a.HasLogin())
			want, err := webfolder.Parse(r.at, "", "")
			if err != nil {
				t.Fatal(err)
			}
			if right, _ := want.File(film); link != right {
				return webfolder.Range{}, webfolder.NotFound
			}
			if r.other {
				return rangeOf(bytes.Repeat([]byte("page"), int(n)/4), int64(len(body))), nil
			}
			return rangeOf(body[:n], int64(len(body))), nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.svc.Close)
	r.svc.mountOf = func(string) datafs.Mount { return r.mounted }
	r.runner = NewRunner(r.svc, RunnerOptions{SettleAge: time.Millisecond})
	t.Cleanup(r.runner.Close)
	ctx := t.Context()
	if r.root, err = r.svc.CreateRoot(ctx, 1, library); err != nil {
		t.Fatal(err)
	}
	if linked {
		if err := r.svc.SetLinkMount(ctx, r.root.ID, r.mount); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.runner.ScanRoot(ctx, strconv.FormatInt(r.root.ID, 10)); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *addressRig) post(path, body string) (int, string) {
	r.Helper()
	req := httptest.NewRequest("POST", "/roots/"+strconv.FormatInt(r.root.ID, 10)+path, strings.NewReader(body))
	w := httptest.NewRecorder()
	Handler(HandlerDeps{Service: r.svc, Owner: func(context.Context) bool { return !r.guest }}).ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

func (r *addressRig) test(url string) AddressTest {
	r.Helper()
	code, body := r.post("/address/test", `{"url":"`+url+`"}`)
	var got AddressTest
	if err := json.Unmarshal([]byte(body), &got); code != 200 || err != nil {
		r.Fatalf("test of %s: %d %s", url, code, body)
	}
	return got
}

func TestFolderAddressIsStoredWithoutShowingItsLogin(t *testing.T) {
	r := newAddressRig(t, "Film (1999).mkv", false)
	shown := func() Root {
		t.Helper()
		w := httptest.NewRecorder()
		Handler(HandlerDeps{Service: r.svc}).ServeHTTP(w, httptest.NewRequest("GET", "/roots?libraryId=1", nil))
		if strings.Contains(w.Body.String(), addressPassword) || strings.Contains(w.Body.String(), "sealed:") {
			t.Fatalf("the page gets the login: %s", w.Body)
		}
		var list struct{ Roots []Root }
		if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || len(list.Roots) != 1 {
			t.Fatalf("%v: %s", err, w.Body)
		}
		return list.Roots[0]
	}
	if got := shown(); got.Address != "" || got.AddressLogin {
		t.Fatalf("an address by itself: %+v", got)
	}
	for _, tc := range []struct {
		name, body, address string
		code                int
		login               bool
	}{
		{"with a login in it", `{"url":"http://me:` + addressPassword + `@nas:9999/dav/"}`, "", 400, false},
		{"with a login in it and one beside it", `{"url":"http://me:` + addressPassword + `@nas:9999/dav/","user":"me","password":"` + addressPassword + `"}`, "", 400, false},
		{"with a login beside it", `{"url":"http://nas:9999/dav/","user":"me","password":"` + addressPassword + `"}`, "http://nas:9999/dav", 200, true},
		{"another folder keeps the login", `{"url":"http://nas:9999/films"}`, "http://nas:9999/films", 200, true},
		{"a slash in the password", `{"url":"https://sample:123/` + addressPassword + `@drive.invalid/dav"}`, "http://nas:9999/films", 400, true},
		{"not an address", `{"url":"nas/films"}`, "http://nas:9999/films", 400, true},
		{"a public address in the open", `{"url":"http://93.184.216.34/","user":"me","password":"` + addressPassword + `"}`, "http://nas:9999/films", 400, true},
		{"no address given", `{}`, "http://nas:9999/films", 400, true},
		{"another service gets no login", `{"url":"http://elsewhere/films"}`, "http://elsewhere/films", 200, false},
		{"a login by itself", `{"url":"http://nas:9999/dav","user":"me","password":"` + addressPassword + `"}`, "http://nas:9999/dav", 200, true},
		{"the login taken away", `{"url":"http://nas:9999/dav","user":"","password":""}`, "http://nas:9999/dav", 200, false},
		{"removed", `{"url":""}`, "", 200, false},
	} {
		if tc.code == 400 { // the test says the same, and asks nobody
			if code, body := r.post("/address/test", tc.body); code != 400 || strings.Contains(body, addressPassword) || len(r.asked) != 0 {
				t.Errorf("%s: tested: %d %s, asked %q", tc.name, code, body, r.asked)
			}
		}
		code, body := r.post("/address", tc.body)
		if strings.Contains(body, addressPassword) {
			t.Errorf("%s: the answer has the login: %s", tc.name, body)
		}
		if got := shown(); code != tc.code || got.Address != tc.address || got.AddressLogin != tc.login {
			t.Errorf("%s: %d, %q, login %v", tc.name, code, got.Address, got.AddressLogin)
		}
	}
	if _, body := r.post("/address", `{"url":"http://nas:9999/dav","user":"me","password":"`+addressPassword+`"}`); body == "" {
		t.Error("no answer")
	}
	// While a change that keeps the login is on its way, the login is taken away.
	kept := typedAddress{}
	root, err := r.svc.GetRoot(t.Context(), r.root.ID)
	if err != nil {
		t.Fatal(err)
	}
	if kept.Address, err = webfolder.Parse("http://nas:9999/films", "", ""); err != nil {
		t.Fatal(err)
	}
	kept.Address, kept.stored = kept.KeepLogin(r.svc.address(root)), &root.address
	if code, _ := r.post("/address", `{"url":"http://nas:9999/dav","user":"","password":""}`); code != 200 {
		t.Fatalf("the login taken away: %d", code)
	}
	if err := r.svc.replaceAddress(t.Context(), r.root.ID, kept.Address, kept.stored); !errors.Is(err, errAddressChanged) || !kept.HasLogin() {
		t.Errorf("the older change: %v", err)
	}
	if got := shown(); got.Address != "http://nas:9999/dav" || got.AddressLogin {
		t.Errorf("the login came back: %+v", got)
	}
	r.guest = true
	for _, path := range []string{"/address", "/address/test"} {
		if code, _ := r.post(path, `{"url":"http://other/dav"}`); code != 403 {
			t.Errorf("%s by somebody else: %d", path, code)
		}
	}
	r.guest = false
	if got := shown(); got.Address != "http://nas:9999/dav" || len(r.asked) != 0 {
		t.Errorf("somebody else did something: %+v, asked %q", got, r.asked)
	}
	var sealed string
	if err := r.db.QueryRow(`SELECT address FROM local_roots`).Scan(&sealed); err != nil || !strings.HasPrefix(sealed, "sealed:local-folder-address/") {
		t.Errorf("stored as %q, %v", sealed, err)
	}
	if _, err := r.db.Exec(`UPDATE local_roots SET address='sealed:elsewhere:x'`); err != nil {
		t.Fatal(err)
	}
	if got := shown(); got.Address != "" || got.AddressLogin {
		t.Errorf("an address that cannot be read: %+v", got)
	}
	if err := r.svc.SetAddress(t.Context(), 12345, webfolder.Address{}); !errors.Is(err, ErrNotFound) {
		t.Errorf("no such folder: %v", err)
	}
	if strings.Contains(r.logs.String(), addressPassword) || !strings.Contains(r.logs.String(), "enter it again") {
		t.Errorf("log: %s", r.logs.String())
	}
}

func TestFolderAddressTestComparesAFilm(t *testing.T) {
	const film = "Films #1/100% Film (1999)/Film (1999) a+b.mkv"
	for _, linked := range []bool{false, true} {
		r := newAddressRig(t, film, linked)
		r.mounted = datafs.Mount{Type: "fuse.rclone", Source: "https://me:" + addressPassword + "@host/dav", Root: "/", Point: r.mount}
		for _, tc := range []struct {
			address string
			other   bool
			want    AddressTest
		}{
			{"http://nas:9999/dav/", false, AddressTest{OK: true}},
			{"http://nas:9999/dav/Films%20%231", false, AddressTest{Reason: webfolder.NotFound}},
			{"http://nas:9999", false, AddressTest{Reason: webfolder.NotFound}},
			{"http://nas:9999/dav", true, AddressTest{Reason: webfolder.Different}},
		} {
			r.other, r.asked = tc.other, nil
			got := r.test(tc.address)
			if got.OK != (got.Millis > 0) || len(r.asked) != 1 {
				t.Errorf("linked %v, %s: %+v, asked %q", linked, tc.address, got, r.asked)
			}
			if got.URL != strings.TrimSuffix(tc.address, "/")+"/Films%20%231/100%25%20Film%20%281999%29/Film%20%281999%29%20a+b.mkv" {
				t.Errorf("linked %v, %s: says it asked for %s", linked, tc.address, got.URL)
			}
			got.Millis, got.URL, tc.want.Folder = 0, "", r.mount
			if got != tc.want {
				t.Errorf("linked %v, %s: %+v, want %+v", linked, tc.address, got, tc.want)
			}
		}
		if root, err := r.svc.GetRoot(t.Context(), r.root.ID); err != nil || root.Address != "" {
			t.Errorf("a test saved the address: %+v, %v", root, err)
		}
	}
}

// A container may have a part of the drive only. The address stands for its top
// folder all the same, and the test says so.
func TestFolderAddressTestOfAPartOfTheDrive(t *testing.T) {
	r := newAddressRig(t, "Film (1999).mkv", false)
	r.mounted = datafs.Mount{Type: "fuse.rclone", Root: "/all/films", Point: r.mount}
	want := AddressTest{Reason: webfolder.NotFound, Folder: r.mount, Inside: "/all/films", URL: "http://nas:9999/films/all/films/Film%20%281999%29.mkv"}
	if got := r.test("http://nas:9999/films"); got != want {
		t.Errorf("%+v, want %+v", got, want)
	}
}

// A link that turns to another film during the test must not pair the address
// of one with the bytes of the other.
func TestFolderAddressTestFollowsATurnedLink(t *testing.T) {
	r := newAddressRig(t, "Film (1999).mkv", true)
	r.mounted = datafs.Mount{Type: "fuse.rclone", Root: "/", Point: r.mount}
	other := filepath.Join(r.mount, "Other (2001).mkv")
	if err := os.WriteFile(other, bytes.Repeat([]byte("other"), 1<<15), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(r.root.Path, "Film (1999).mkv")
	turned := false
	r.svc.mountOf = func(string) datafs.Mount {
		if !turned {
			turned = true
			if err := errors.Join(os.Remove(link), os.Symlink(other, link)); err != nil {
				t.Error(err)
			}
		}
		return r.mounted
	}
	r.test(r.at)
	if len(r.asked) != 1 || !strings.HasSuffix(r.asked[0], "/Other%20%282001%29.mkv") {
		t.Errorf("the open film is the other one, asked %q", r.asked)
	}
}

// The mount may hang for long. Meanwhile the owner may take the login away, and
// more tests must not pile up on the mount.
func TestFolderAddressTestWhileTheMountHangs(t *testing.T) {
	r := newAddressRig(t, "Film (1999).mkv", false)
	set := func(body string) {
		t.Helper()
		if code, answer := r.post("/address", body); code != 200 {
			t.Fatalf("address: %d %s", code, answer)
		}
	}
	set(`{"url":"` + r.at + `","user":"me","password":"` + addressPassword + `"}`)
	hangs, wakes := make(chan struct{}), make(chan struct{})
	r.svc.mountOf = func(string) datafs.Mount {
		select {
		case hangs <- struct{}{}:
			<-wakes
		default:
		}
		return r.mounted
	}
	type answer struct {
		code int
		body string
	}
	done := make(chan answer, 1)
	begin := func() {
		go func() {
			code, body := r.post("/address/test", `{"url":"`+r.at+`"}`)
			done <- answer{code, body}
		}()
		<-hangs
	}
	begin()
	if code, body := r.post("/address/test", `{"url":"`+r.at+`"}`); code != 409 || !strings.Contains(body, "folder_address_busy") {
		t.Errorf("a second test: %d %s", code, body)
	}
	set(`{"url":"` + r.at + `","user":"","password":""}`)
	wakes <- struct{}{}
	if got := <-done; got.code != 200 || !strings.Contains(got.body, `"changed"`) || len(r.asked) != 0 {
		t.Errorf("with a login that was taken away: %d %s, asked %q", got.code, got.body, r.asked)
	}

	typed, err := webfolder.Parse(r.at, "", "")
	if err != nil {
		t.Fatal(err)
	}
	a := webfolder.Grant{Address: typed}
	// A test that nobody waits for any more still holds its place.
	ctx, leave := context.WithCancel(t.Context())
	left := make(chan error, 1)
	go func() {
		_, err := r.svc.TestAddress(ctx, r.root.ID, a)
		left <- err
	}()
	<-hangs
	leave()
	if err := <-left; !errors.Is(err, context.Canceled) {
		t.Errorf("a caller who left: %v", err)
	}
	if _, err := r.svc.TestAddress(t.Context(), r.root.ID, a); !errors.Is(err, errAddressBusy) {
		t.Errorf("beside a hanging test: %v", err)
	}
	wakes <- struct{}{}
	for busy := true; busy; _, busy = r.svc.addressTests.Load(r.root.ID) {
		runtime.Gosched()
	}
	if _, err := r.svc.TestAddress(t.Context(), r.root.ID, a); err != nil {
		t.Errorf("after the hanging test: %v", err)
	}
}

// The place below the mount's top is what the service knows the file by. A
// mount that doesn't tell its top leaves the link folder, else the library.
func TestFolderAddressPlace(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	links, library, arr := filepath.Join(base, "mnt", "links"), filepath.Join(base, "library"), filepath.Join(base, "drive")
	for _, dir := range []string{links, library, arr} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mnt := filepath.Join(base, "mnt")
	for _, tc := range []struct {
		name  string
		mount datafs.Mount
		link  string
		file  string
		want  string
		sure  bool
	}{
		{"a cloud mount", datafs.Mount{Type: "fuse.rclone", Root: "/", Point: mnt}, links, filepath.Join(links, "a", "b.mkv"), "links/a/b.mkv", true},
		{"a folder of a mount in a container", datafs.Mount{Type: "fuse.rclone", Root: "/all/films", Point: mnt}, "", filepath.Join(mnt, "b.mkv"), "all/films/b.mkv", true},
		{"joined folders", datafs.Mount{Type: "fuse.mergerfs", Root: "/", Point: mnt}, links, filepath.Join(links, "a", "b.mkv"), "a/b.mkv", false},
		{"a disk", datafs.Mount{Type: "ext4", Root: "/", Point: "/"}, "", filepath.Join(library, "a", "b.mkv"), "a/b.mkv", false},
		{"the drive of a connected app", datafs.Mount{}, "", filepath.Join(arr, "a", "b.mkv"), "a/b.mkv", false},
		{"nowhere", datafs.Mount{}, "", filepath.Join(base, "b.mkv"), "", false},
	} {
		s := &Service{
			mountOf:   func(string) datafs.Mount { return tc.mount },
			linkPaths: func(context.Context, string) scan.LinkPaths { return scan.LinkPaths{Mounts: []string{arr}} },
		}
		got, ok := s.addressPlace(t.Context(), Root{Path: library, LinkMount: tc.link}, tc.file)
		if ok != (tc.want != "") || got.rel != tc.want || got.sure != tc.sure {
			t.Errorf("%s: %+v, %v", tc.name, got, ok)
		}
	}
}

func TestFolderAddressTestWithoutAFilmOrFolder(t *testing.T) {
	r := newAddressRig(t, "notes.txt", false)
	if got := r.test("http://nas:9999/dav"); got.OK || got.Reason != addressNoFilm || len(r.asked) != 0 {
		t.Errorf("no film: %+v, asked %q", got, r.asked)
	}
	r = newAddressRig(t, "Film (1999).mkv", false)
	if err := os.Remove(filepath.Join(r.mount, "Film (1999).mkv")); err != nil {
		t.Fatal(err)
	}
	if got := r.test("http://nas:9999/dav"); got.OK || got.Reason != addressFolder || len(r.asked) != 0 {
		t.Errorf("a film that is gone: %+v, asked %q", got, r.asked)
	}
}

func TestWithinLimitLeavesHangingWork(t *testing.T) {
	hang := make(chan struct{})
	defer close(hang)
	ctx, cancel := context.WithCancel(t.Context())
	started := make(chan struct{})
	go func() { <-started; cancel() }()
	_, err := withinLimit(ctx, time.Hour, func(context.Context) (int, error) {
		close(started)
		<-hang
		return 0, io.ErrUnexpectedEOF
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("hanging work: %v", err)
	}
	if n, err := withinLimit(t.Context(), time.Hour, func(context.Context) (int, error) { return 3, core.ErrNotFound }); n != 3 || !errors.Is(err, core.ErrNotFound) {
		t.Errorf("work that ends: %d, %v", n, err)
	}
}
