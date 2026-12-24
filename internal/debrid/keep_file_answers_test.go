package debrid

import (
	"cmp"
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

// fileAnswers is, for each provider, the request that lists the files of a
// finished item 77 and its answers: %s in body is the item's file list.
var fileAnswers = []struct {
	kind, path string
	body       string // of the whole answer
	field      string // the list's name, "" where the list is the answer
	file, none string // a file, and one without a name
	links      string // what else a list of one file needs
	empty      string // and one of none
	gone       string // the provider's code for links it has removed
	adds       bool   // Keep adds are measured
}{
	{kind: "realdebrid", path: "/torrents/info/77", body: `{"id":"77","hash":"HASH","status":"downloaded"%s}`, field: "files", adds: true,
		file: `{"id":1,"path":"/Film.mkv","bytes":2000000000,"selected":1}`, none: `{"id":1,"path":"","bytes":9,"selected":1}`, links: `,"links":["https://rd.example/film"]`, empty: `,"links":[]`,
		gone: `{"error":"unavailable_file","error_code":19}`},
	{kind: "alldebrid", path: "/v4/magnet/files", body: `{"status":"success","data":{"magnets":[{"id":"77"%s}]}}`, field: "files", adds: true,
		file: `{"n":"Film.mkv","s":2000000000,"l":"https://alldebrid.com/f/film"}`, none: `{"n":"","s":9,"l":"https://alldebrid.com/f/none"}`},
	{kind: "torbox", path: "/torrents/mylist", body: `{"success":true,"data":{"id":77,"hash":"HASH","created_at":"NOW","download_present":true,"download_finished":true,"download_state":"cached"%s}}`, field: "files", adds: true,
		file: `{"id":1,"name":"Film.mkv","size":2000000000}`, none: `{"id":1,"name":"","size":9}`},
	{kind: "debridlink", path: "/seedbox/list", body: `{"success":true,"value":[{"id":"77","hashString":"HASH","downloadPercent":100%s}]}`, field: "files",
		file: `{"id":"1","name":"Film.mkv","size":2000000000,"downloadPercent":100,"downloadUrl":"https://cdn.example/film"}`, none: `{"id":"1","name":"","size":9,"downloadPercent":100}`},
	{kind: "offcloud", path: "/cloud/explore/77", body: `%s`, adds: true,
		file: `{"id":"1","path":"Film.mkv","size":2000000000,"url":"https://cdn.example/film"}`, none: `{"id":"1","path":"","size":9,"url":"https://cdn.example/none"}`},
	{kind: "torrin", path: "/api/jobs/77", body: `{"id":"77","info_hash":"HASH","status":"complete"%s}`, field: "stream_urls",
		file: `{"file_name":"Film.mkv","size":2000000000,"signed_url":"https://cdn.example/film"}`, none: `{"file_name":"","size":9,"signed_url":"https://cdn.example/none"}`},
}

type fileListed uint8

const (
	listUnread   fileListed = iota // the read failed: it says nothing
	listNotGiven                   // a whole answer without a usable list
	listGiven
)

// A whole answer that lists no file, one without a name, or what is no list at
// all, says that a finished item's files are not listed. Every other answer is
// a read that failed: a part of an answer, whatever it lists, a refusal and an
// error. The detail read and the add's own file read judge alike, and an add
// whose files are not known either way is open, never failed, unless the
// provider says that the item is gone.
func TestFileAnswers(t *testing.T) {
	for _, p := range fileAnswers {
		list := func(rows, links string) string {
			if p.field != "" {
				rows = fmt.Sprintf(`,%q:%s%s`, p.field, rows, links)
			}
			return fmt.Sprintf(p.body, rows)
		}
		file := list("["+p.file+"]", p.links)
		for _, tc := range []struct {
			name   string
			status int
			body   string
			want   fileListed
		}{
			{"files", 200, file, listGiven},
			{"no file", 200, list("[]", p.empty), listNotGiven},
			{"a file without a name", 200, list("["+p.none+"]", p.links), listNotGiven},
			{"files, in part", 206, file, listUnread},
			{"no file, in part", 206, list("[]", p.empty), listUnread},
			{"a file without a name, in part", 206, list("["+p.none+"]", p.links), listUnread},
			{"null for the list", 200, list("null", ""), listNotGiven},
			{"an object for the list", 200, list("{}", ""), listNotGiven},
			{"a file nobody can read", 200, list(`["x"]`, p.links), listNotGiven},
			{"no list", 200, fmt.Sprintf(p.body, map[bool]string{true: "{}"}[p.field == ""]), listNotGiven},
			{"not JSON", 200, "<html>", listUnread},
			{"cut short", 200, file[:len(file)-2], listUnread},
			{"nothing", 200, "", listUnread},
			{"refused", 403, `{"error":"permission_denied"}`, listUnread},
			{"links removed", 200, cmp.Or(p.gone, `{"status":"error","success":false,"error":{"code":"MAGNET_INVALID_ID","message":"removed"}}`), listUnread},
			{"server error", 503, `{}`, listUnread},
			{"no hash of the item", 200, strings.Replace(file, "HASH", "", 1), listNotGiven},
			{"no hash of a torrent", 200, strings.Replace(file, "HASH", "x", 1), listNotGiven},
			{"no hash, in part", 206, strings.Replace(file, "HASH", "", 1), listUnread},
			{"another hash", 200, strings.Replace(file, "HASH", strings.Repeat("9", 40), 1), listUnread},
			{"no magnet", 200, `{"status":"success","data":{"magnets":[]}}`, listNotGiven},
		} {
			if tc.name == "no magnet" && p.kind != "alldebrid" {
				continue
			}
			if strings.Contains(tc.name, "hash") && !strings.Contains(p.body, "HASH") {
				continue // this answer names none
			}
			switch {
			case p.kind == "torrin" && (tc.name == "an object for the list" || tc.name == "a file nobody can read"):
				tc.want = listUnread // nor is the job's state read then
			case tc.name == "links removed" && (p.kind == "realdebrid" || p.kind == "torrin"):
				tc.want = listNotGiven // an answer that does not name the item
			}
			t.Run(p.kind+"/"+tc.name, func(t *testing.T) {
				f := newLifecycle(t, p.kind, "ready")
				made := f.clock.now().UTC().Format(time.RFC3339)
				body := strings.NewReplacer("HASH", testHash, "NOW", made).Replace(tc.body)
				removed := false
				intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
					removed = removed || endpointClass(apiRequest{method: r.Method, path: r.URL.Path, query: r.URL.Query()}) == "delete"
					if r.URL.Path != p.path || p.kind == "torbox" && r.URL.Query().Get("id") == "" {
						return false
					}
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, body)
					return true
				})
				s := keepAll(f.service(store.OpenTest(t), nil))
				files, err := keepFiles(core.WithKeptBackground(t.Context()), s.active()[0].p, testHash, "77")
				got := listUnread
				switch {
				case err == nil:
					got = listGiven
				case errors.Is(err, ErrFilesIncomplete):
					got = listNotGiven
				}
				if got != tc.want || (got == listGiven) != (len(files) == 1) {
					t.Errorf("the detail read says %d, want %d: %+v, %v", got, tc.want, files, err)
				}
				if !p.adds {
					return
				}
				r, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true}))
				ok := r.Outcome == KeepPending || r.Outcome == KeepUncertain
				if tc.want == listNotGiven && p.kind != "realdebrid" && !strings.Contains(tc.name, "hash") { // whose links are checked first; and without a hash the add's item is not confirmed
					ok = r.Outcome == KeepPending && errors.Is(err, ErrFilesIncomplete)
				} else if tc.want == listGiven {
					ok = r.Outcome == KeepReady
				} else if tc.want == listUnread {
					ok = ok && !errors.Is(err, ErrFilesIncomplete)
				}
				if p.kind == "alldebrid" && tc.name == "links removed" { // its own answer that there is no such item
					ok = r.Outcome == KeepFailed && errors.Is(err, errKeepItemGone)
				}
				if !ok || !r.Sent || r.ItemID != "77" || r.SelectionStop != "" || removed {
					t.Errorf("receipt %+v, removed %v, %v", r, removed, err)
				}
			})
		}
	}
}
