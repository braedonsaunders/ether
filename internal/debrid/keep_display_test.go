package debrid

import (
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

func TestCleanupDisplay(t *testing.T) {
	for _, p := range obsRowProviders() {
		t.Run(p.kind, func(t *testing.T) {
			extra := map[string]string{
				config.DebridRealDebrid: `"filename":"row","bytes":42,"added":"2026-12-19T12:00:00Z"`,
				config.DebridAllDebrid:  fmt.Sprintf(`"filename":"row","size":42,"uploadDate":%d`, obsTime.Unix()),
				config.DebridTorBox:     `"name":"row","size":42,"created_at":"2026-12-19T12:00:00Z"`,
				config.DebridDebridLink: fmt.Sprintf(`"name":"row","size":42,"created":%d,"files":[{"name":"part","size":42}]`, obsTime.Unix()),
				config.DebridOffcloud:   `"fileName":"row","fileSize":42,"createdOn":"2026-12-19T12:00:00Z"`,
				config.DebridTorrin:     `"name":"row","size":42,"stream_urls":[{"file_name":"part","size":42}]`,
			}[p.kind]
			row := strings.TrimSuffix(p.row("1", testHash, obsHeld(p.kind)), "}") + "," + extra + "}"
			s, n := obsService(t, []string{p.kind}, func(_ string, r *http.Request) (int, string) {
				if r.URL.Path == "/queued/getqueued" {
					return 200, ""
				}
				return 200, p.list(row)
			})
			o := s.ObserveKeepAccounts(t.Context(), obsClock)[0]
			count := int32(2)
			if p.kind == config.DebridTorBox {
				count++
			}
			if o.Coverage != CoverageComplete || len(o.Rows) != 1 || o.Rows[0].State != ObservedFinished || n[p.kind].Load() != count {
				t.Fatalf("listing %+v", o)
			}
			d := o.Display[o.Rows[0]]
			name, size, added, files := d.Name, d.Size, d.Added, d.Selected
			if name != "row" || size != 42 || !added.Equal(obsTime) {
				t.Fatalf("%q %d %v", name, size, added)
			}
			switch p.kind {
			case config.DebridDebridLink, config.DebridTorrin:
				if len(files) != 1 || files[0] != (KeepFile{"part", 42, true}) {
					t.Fatalf("files %v", files)
				}
			default:
				if files != nil {
					t.Fatal("invented selection")
				}
			}
		})
	}
}

// A name or a file that repeats the account's key is not shown.
func TestCleanupDisplayCredential(t *testing.T) {
	item := func(id string) ObservedItem { return ObservedItem{Kind: ObservedTorrent, ID: id} }
	o := Observation{Display: map[ObservedItem]ObservedDisplay{
		item("1"): {Name: "a " + testKey, Size: 1},
		item("2"): {Name: "b", Size: 2, Selected: []KeepFile{{"x/" + testKey, 2, true}}},
		item("3"): {Name: "c", Size: 3, Selected: []KeepFile{{"x", 3, true}}},
	}}
	o.guardDisplay(testKey)
	for id, want := range map[string]ObservedDisplay{"1": {Size: 1}, "2": {Size: 2}, "3": {Name: "c", Size: 3, Selected: []KeepFile{{"x", 3, true}}}} {
		if d := o.Display[item(id)]; !reflect.DeepEqual(d, want) {
			t.Errorf("%s: %+v, want %+v", id, d, want)
		}
	}
}

// A skipped row matters for a backup. Keep's ordinary v1 walk still
// reports its original coverage and retains the same positive evidence,
// on both readers.
func TestAccountBackupSkippedRows(t *testing.T) {
	for _, tc := range []struct {
		name, kind, path, body string
		rows                   int
	}{
		{"v2 only", "realdebrid", "/torrents", `[{"id":"1","hash":"` + strings.Repeat("a", 64) + `","status":"downloaded"}]`, 0},
		{"mixed", "realdebrid", "/torrents", `[{"id":"1","hash":"` + strings.Repeat("a", 64) + `","status":"downloaded"},{"id":"2","hash":"` + testHash + `","status":"downloaded"}]`, 1},
		{"other queue type", "torbox", "/queued/getqueued", `{"success":true,"data":[{"id":1,"type":"usenet"}]}`, 0},
		{"mixed queue", "torbox", "/queued/getqueued", `{"success":true,"data":[{"id":1,"type":"usenet"},{"id":2,"type":"torrent","hash":"` + testHash + `"}]}`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := obsService(t, []string{tc.kind}, func(_ string, r *http.Request) (int, string) {
				if r.URL.Path == tc.path {
					return 200, tc.body
				}
				return 200, ""
			})
			for _, ordinary := range []Observation{s.ObserveKeepAccounts(t.Context(), obsClock)[0], s.ObserveKeepAccount(t.Context(), "id-"+tc.kind, obsClock)} {
				if ordinary.Coverage != CoverageComplete || ordinary.Err != nil || len(ordinary.Rows) != tc.rows {
					t.Fatalf("ordinary coverage %v, rows %v, err %v", ordinary.Coverage, ordinary.Rows, ordinary.Err)
				}
				if ordinary.CompleteForBackup(len(ordinary.Rows)) {
					t.Error("offered as a complete backup after omitting a row")
				}
				if !ordinary.CompleteForRestore() {
					t.Error("another kind of content blocks a restore")
				}
			}
		})
	}
}
