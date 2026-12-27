package debrid

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A finished item whose files the provider serves as one archive, or whose
// list cannot be recorded, has files Keep can never choose: it is not an
// unread one.
func TestKeepFilesUnusable(t *testing.T) {
	name, whole := "", false
	opts := fastOpts("https://provider.invalid")
	opts.HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := fmt.Sprintf(`{"success":true,"data":{"id":7,"hash":%q,"download_finished":true,"download_present":true,"files":[{"id":8,"name":%q,"size":99,"zipped":%t}]}}`, testHash, name, whole)
		if r.URL.Path == "/seedbox/list" {
			body = fmt.Sprintf(`{"success":true,"value":[{"id":"7","hashString":%q,"downloadPercent":100,"files":[{"name":%q,"size":99}]}]}`, testHash, name)
		}
		return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	for _, p := range []Provider{newTorBox(testKey, opts), newDebridLink(testKey, opts)} {
		for _, tc := range []struct {
			name, path string
			whole, use bool
		}{{"a file", "Film.mkv", false, true}, {"one archive", "Film.mkv", true, false}, {"a link", "https://host/Film.mkv", false, false}} {
			if tc.whole && p.Kind() != "torbox" {
				continue
			}
			t.Run(p.Kind()+", "+tc.name, func(t *testing.T) {
				name, whole = tc.path, tc.whole
				files, err := keepFiles(core.WithKeptBackground(t.Context()), p, testHash, "7")
				if tc.name == "a link" {
					if files != nil || !errors.Is(err, errKeepNoFile) || !errors.Is(err, ErrListIncomplete) {
						t.Fatal(files, err)
					}
					files, err = keepNoFile(), nil // as Keep's view of the account says it
				}
				if err != nil || len(files) != 1 {
					t.Fatal(files, err)
				}
				for _, target := range []*core.ReleaseTarget{nil, {ExactFile: files[0].Path}, {ExactFile: files[0].Path, AllowNonVideo: true}} {
					rel := keepFilm()
					rel.Target = target
					if _, err := KeepChoose([]File{{Path: files[0].Path, Size: files[0].Size}}, rel, nil); (err == nil) != tc.use {
						t.Errorf("%+v under target %+v can be chosen: %v", files, target, err)
					}
				}
			})
		}
	}
}

// A finished TorBox item served as one archive ends a Keep add: Keep never
// binds a file out of an archive, so none is looked for in it.
func TestKeepAddZipped(t *testing.T) {
	f := newLifecycle(t, "torbox", "ready")
	links := 0
	intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/torrents/requestdl":
			links++
		case "/torrents/mylist":
			row := fmt.Sprintf(`{"id":77,"hash":%q,"name":"Film","download_present":true,"download_finished":true,"files":[{"id":0,"name":"Film.mkv","size":4000000000,"zipped":true}]}`, testHash)
			if f.adds.Load() == 0 {
				row = "[]"
			} else if r.URL.Query().Get("id") == "" {
				row = "[" + row + "]"
			}
			tbOK(w, row)
			return true
		}
		return false
	})
	s := keepAll(f.service(store.OpenTest(t), nil))
	r, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true}))
	if !errors.Is(err, errNoVideo) || !r.Sent || r.Outcome != KeepFailed || r.ItemID != "77" || r.SelectionStop != "" || links != 0 {
		t.Fatalf("receipt %+v, %d links asked, %v", r, links, err)
	}
}

// Only an answer about the finished item that lists its files incompletely
// is ErrFilesIncomplete. A read that failed or was not made, and an answer
// about another item or one that has not finished, says nothing of them.
func TestFilesIncomplete(t *testing.T) {
	const other = "0123456789abcdef0123456789abcdef01234567"
	opts := fastOpts("https://provider.invalid")
	state, hash, files, status := "", "", "", 0
	opts.HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body, done := "", state == "finished"
		pick := func(yes, no string) string {
			if done {
				return yes
			}
			return no
		}
		switch path := r.URL.Path; {
		case strings.HasPrefix(path, "/torrents/info/"):
			body = fmt.Sprintf(`{"id":"7","hash":%q,"status":%q,%s}`, hash, pick("downloaded", "downloading"), files)
		case path == "/v4.1/magnet/status":
			body = fmt.Sprintf(`{"status":"success","data":{"magnets":[{"id":7,"hash":%q,"statusCode":%s}]}}`, hash, pick("4", "1"))
		case path == "/v4/magnet/files":
			body = fmt.Sprintf(`{"status":"success","data":{"magnets":[%s]}}`, files)
		case path == "/torrents/mylist":
			body = fmt.Sprintf(`{"success":true,"data":{"id":7,"hash":%q,"download_finished":%t,"download_present":%t,%s}}`, hash, done, done, files)
		case path == "/seedbox/list":
			body = fmt.Sprintf(`{"success":true,"value":[{"id":"7","hashString":%q,"downloadPercent":%s,%s}]}`, hash, pick("100", "50"), files)
		case path == "/cloud/status":
			body = fmt.Sprintf(`{"status":%q}`, pick("downloaded", "downloading"))
		case path == "/cloud/explore/7":
			body = files
		case path == "/api/jobs/7":
			body = fmt.Sprintf(`{"id":"7","info_hash":%q,"status":%q,%s}`, hash, pick("complete", "downloading"), files)
		default:
			t.Errorf("unexpected %s %s", r.Method, path)
		}
		return &http.Response{Request: r, StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	for _, c := range []struct {
		p        Provider
		complete string
		short    map[string]string // incomplete lists
	}{
		{newRealDebrid(testKey, opts), `"files":[{"id":1,"path":"/Film.mkv","bytes":99,"selected":1}],"links":["l"]`, map[string]string{
			"no file":             `"files":[],"links":[]`,
			"no file selected":    `"files":[{"id":1,"path":"/Film.mkv","bytes":99,"selected":0}],"links":[]`,
			"a link short":        `"files":[{"id":1,"path":"/Film.mkv","bytes":99,"selected":1},{"id":2,"path":"/a.srt","bytes":9,"selected":1},{"id":3,"path":"/b.srt","bytes":9,"selected":1}],"links":["l","m"]`,
			"a file with no name": `"files":[{"id":1,"path":"","bytes":99,"selected":1}],"links":["l"]`,
		}},
		{newAllDebrid(testKey, opts), `{"id":7,"files":[{"n":"Film.mkv","s":99,"l":"x"}]}`, map[string]string{
			"no file":                       `{"id":7,"files":[]}`,
			"no list":                       ``,
			"a file with no name":           `{"id":7,"files":[{"n":"Film.mkv","s":99,"l":"x"},{"n":"","s":9,"l":"y"}]}`,
			"a file with no name, a folder": `{"id":7,"files":[{"n":"Film","e":[{"n":"Film.mkv","s":99,"l":"x"},{"n":"","s":9,"l":"y"}]}]}`,
		}},
		{newTorBox(testKey, opts), `"files":[{"id":8,"name":"Film.mkv","size":99}]`, map[string]string{
			"no file":             `"files":[]`,
			"a file with no name": `"files":[{"id":8,"name":"Film.mkv","size":99},{"id":9,"name":"","size":9}]`,
		}},
		{newDebridLink(testKey, opts), `"files":[{"name":"Film.mkv","size":99}]`, map[string]string{
			"no file":             `"files":[]`,
			"a file with no name": `"files":[{"name":"","size":99}]`,
			"one archive":         `"isZip":true,"files":[{"name":"Film.mkv","size":99}]`,
		}},
		{newOffcloud(testKey, opts), `[{"path":"Film.mkv","size":99,"url":"x"}]`, map[string]string{
			"no file":             `[]`,
			"a file with no name": `[{"path":"","size":99,"url":"x"}]`,
		}},
		{newTorrin(testKey, opts), `"stream_urls":[{"file_name":"Film.mkv","size":99,"signed_url":"x"}]`, map[string]string{
			"no file":             `"stream_urls":[]`,
			"a file with no name": `"stream_urls":[{"file_name":"","size":99,"signed_url":"x"}]`,
		}},
	} {
		read := func(s, h, f string, code int) error {
			state, hash, files, status = s, h, f, code
			_, err := keepFiles(core.WithKeptBackground(t.Context()), c.p, testHash, "7")
			return err
		}
		if err := read("finished", testHash, c.complete, 200); err != nil {
			t.Errorf("%s, a complete list: %v", c.p.Kind(), err)
		}
		for name, f := range c.short {
			if err := read("finished", testHash, f, 200); !errors.Is(err, ErrFilesIncomplete) {
				t.Errorf("%s, %s: %v", c.p.Kind(), name, err)
			}
			if err := read("moving", testHash, f, 200); err == nil || errors.Is(err, ErrFilesIncomplete) {
				t.Errorf("%s, %s, not finished: %v", c.p.Kind(), name, err)
			}
			if err := read("finished", other, f, 200); c.p.Kind() != "offcloud" && (err == nil || errors.Is(err, ErrFilesIncomplete)) {
				t.Errorf("%s, %s, another item: %v", c.p.Kind(), name, err) // Offcloud's answer names no hash
			}
			if err := read("finished", testHash, f, 503); err == nil || errors.Is(err, ErrFilesIncomplete) {
				t.Errorf("%s, %s, a failed read: %v", c.p.Kind(), name, err)
			}
		}
	}
	for _, err := range []error{ErrListIncomplete, ErrTransient, ErrRateLimited, errRDListBudget} {
		if errors.Is(err, ErrFilesIncomplete) {
			t.Errorf("%v is an incomplete file list", err)
		}
	}
}

// An add whose item has finished with an incomplete file list is pending:
// the item it names is recorded and read again. One whose files Keep refuses
// has failed. Neither is removed, also with removal of uncached items on.
func TestKeepAddFilesIncomplete(t *testing.T) {
	const film = `{"id":0,"name":"Film.mkv","size":4000000000}`
	for _, tc := range []struct {
		name, files string
		pending     bool
	}{{"no file", ``, true}, {"a file without a name", film + `,{"id":1,"name":"","size":9}`, true}, {"no video", `{"id":0,"name":"Film.txt","size":9}`, false}} {
		for _, removal := range []bool{false, true} {
			for _, download := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, removal %v, download %v", tc.name, removal, download), func(t *testing.T) {
					f := newLifecycle(t, "torbox", map[bool]string{false: "ready", true: "cleanup"}[removal])
					removed := 0
					intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
						switch r.URL.Path {
						case "/torrents/controltorrent":
							removed++
						case "/torrents/mylist":
							row := fmt.Sprintf(`{"id":77,"hash":%q,"name":"Film","created_at":%q,"download_present":true,"download_finished":true,"files":[%s]}`, testHash, f.clock.now().UTC().Format(time.RFC3339), tc.files)
							if f.adds.Load() == 0 {
								row = "[]"
							} else if r.URL.Query().Get("id") == "" {
								row = "[" + row + "]"
							}
							tbOK(w, row)
							return true
						}
						return false
					})
					s := keepAll(f.service(store.OpenTest(t), nil))
					r, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: download}))
					want := KeepFailed
					if tc.pending {
						want = KeepPending
					}
					if err == nil || !r.Sent || r.Outcome != want || r.ItemID != "77" || r.SelectionStop != "" || removed != 0 {
						t.Fatalf("receipt %+v, removed %d, %v", r, removed, err)
					}
				})
			}
		}
	}
}

// An item found on the account before the add, finished and without a usable
// file list: nothing was sent, so nothing is pending, and the release is
// refused there.
func TestKeepAddFindsUnlisted(t *testing.T) {
	f := newLifecycle(t, "torbox", "ready")
	intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/torrents/mylist" {
			return false
		}
		row := fmt.Sprintf(`{"id":77,"hash":%q,"name":"Film","download_present":true,"download_finished":true,"files":[]}`, testHash)
		if r.URL.Query().Get("id") == "" {
			row = "[" + row + "]"
		}
		tbOK(w, row)
		return true
	})
	s := keepAll(f.service(store.OpenTest(t), nil))
	s.active()[0].p.(*torBox).rememberKnown(testHash, "77")
	r, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm()}))
	if err == nil || r.Sent || r.Outcome == KeepPending || f.adds.Load() != 0 {
		t.Fatalf("receipt %+v, %v", r, err)
	}
	if got := KeepPreSendOf(err); got != KeepPreSendRefused {
		t.Fatalf("class %v of %v", got, err)
	}
}
