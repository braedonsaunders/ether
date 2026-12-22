package debrid

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

// oddRows are elements no provider writes: each makes the array it stands in
// unreadable. {} has none of the fields a row needs.
var oddRows = []string{"null", "{}", "[]", `"x"`, "7"}

// placed puts odd before and after good.
func placed(good, odd string) map[string]string {
	return map[string]string{"first": "[" + odd + "," + good + "]", "last": "[" + good + "," + odd + "]"}
}

// An element of an account listing that Keep cannot read may be any item, so
// nothing is absent from that listing. The rows beside it are still shown.
func TestKeepListingWithAnUnreadableRow(t *testing.T) {
	type listing struct{ name, kind, row string }
	listings := []listing{{"queue", config.DebridTorBox, `{"id":9,"type":"torrent","hash":"` + testHash + `"}`}}
	for _, kind := range obsListingKinds {
		listings = append(listings, listing{kind, kind, wholeRow(kind)})
	}
	for _, l := range listings {
		for _, odd := range oddRows {
			for place, rows := range placed(l.row, odd) {
				t.Run(fmt.Sprintf("%s/%s %s", l.name, odd, place), func(t *testing.T) {
					s, _ := obsService(t, []string{l.kind}, func(_ string, r *http.Request) (int, string) {
						if (r.URL.Path == tbQueuePath) != (l.name == "queue") {
							return 200, ""
						}
						return 200, wholeList(l.kind, rows)
					})
					ctx := keepReadContext(t.Context())
					o := s.ObserveKeepAccounts(ctx, obsClock)[0]
					if o.CanProveAbsence() || o.Coverage == CoverageComplete && o.Err == nil {
						t.Errorf("coverage %v, err %v: the listing passes for a whole one", o.Coverage, o.Err)
					}
					if len(o.Rows) != 1 {
						t.Errorf("the row beside it is lost: %v (%v)", o.Rows, o.Err)
					}
					// The matcher goes on with the rows it can read, unless an add
					// relies on that page: the odd row may be the wanted torrent.
					paged := l.kind == config.DebridRealDebrid || l.kind == config.DebridOffcloud
					if inv := readInventories(s, ctx)[0]; (inv.Err != nil) != paged || len(inv.Items[testHash]) != 1 {
						t.Errorf("the matcher: items %v, err %v", inv.Items, inv.Err)
					}
				})
			}
		}
	}
}

// A file is picked by its place among the others, so one element Keep cannot
// read refuses the whole list, in every array an item's files are read from.
func TestKeepFilesWithAnUnreadableRow(t *testing.T) {
	hash := `"` + testHash + `"`
	magnet := `{"id":7,"hash":` + hash + `,"statusCode":4}`
	const adFile, dlFile = `{"n":"Movie.mkv","s":99,"l":"redact"}`, `{"id":"f","name":"Movie.mkv","size":99}`
	const rdFile = `{"id":1,"path":"/Movie.mkv","bytes":99,"selected":1}`
	rd := func(files, links string) string {
		return `{"id":"7","hash":` + hash + `,"status":"downloaded","files":` + files + `,"links":` + links + `}`
	}
	ad := func(files string) string {
		return wholeList(config.DebridAllDebrid, `[{"id":"7","files":`+files+`}]`)
	}
	dlRow := `{"id":"7","hashString":` + hash + `,"downloadPercent":100,"files":[` + dlFile + `]}`
	noSize := func(file string) string {
		return strings.NewReplacer(`"s":99,`, "", `,"bytes":99`, "", `,"size":99`, "").Replace(file)
	}
	for _, a := range []struct {
		name, kind, request, good string
		answer                    func(rows string) string
		odd                       []string
	}{
		{"files", config.DebridRealDebrid, "/torrents/info/7", rdFile, func(rows string) string { return rd(rows, `["redact"]`) }, nil},
		{"links", config.DebridRealDebrid, "/torrents/info/7", `"redact"`, func(rows string) string {
			return rd(`[`+rdFile+`,{"id":2,"path":"/Other.mkv","bytes":98,"selected":1}]`, rows)
		}, []string{`""`, `"redact"`}}, // two files never share one link
		{"files", config.DebridAllDebrid, "/v4/magnet/files", adFile, ad, []string{`{"s":99,"l":"redact"}`, `{"n":"d","e":7}`}},
		{"a folder's files", config.DebridAllDebrid, "/v4/magnet/files", adFile, func(rows string) string { return ad(`[{"n":"d","e":` + rows + `}]`) }, nil},
		{"a deep folder's files", config.DebridAllDebrid, "/v4/magnet/files", adFile, func(rows string) string {
			return ad(`[` + adFile + `,{"n":"d","e":[{"n":"e","e":` + rows + `}]}]`)
		}, nil},
		{"magnets", config.DebridAllDebrid, "/v4.1/magnet/status", magnet, func(rows string) string { return wholeList(config.DebridAllDebrid, rows) }, nil},
		{"magnets with files", config.DebridAllDebrid, "/v4/magnet/files", `{"id":"7","files":[` + adFile + `]}`, func(rows string) string { return wholeList(config.DebridAllDebrid, rows) }, nil},
		{"files", config.DebridTorBox, tbListPath, `{"id":8,"name":"Movie.mkv","size":99}`, func(rows string) string {
			return wholeList(config.DebridTorBox, `{"id":7,"hash":`+hash+`,"download_finished":true,"download_present":true,"files":`+rows+`}`)
		}, nil},
		{"items", config.DebridDebridLink, "/seedbox/list", dlRow, func(rows string) string { return wholeList(config.DebridDebridLink, rows) }, nil},
		{"files", config.DebridDebridLink, "/seedbox/list", dlFile, func(rows string) string {
			return wholeList(config.DebridDebridLink, `[{"id":"7","hashString":`+hash+`,"downloadPercent":100,"files":`+rows+`}]`)
		}, nil},
		{"files", config.DebridOffcloud, "/cloud/explore/7", `{"path":"Movie.mkv","size":99,"url":"redact"}`, func(rows string) string { return rows }, nil},
		{"wrapped files", config.DebridOffcloud, "/cloud/explore/7", `{"name":"Movie.mkv","size":99,"url":"redact"}`, func(rows string) string { return `{"files":` + rows + `}` }, nil},
		{"streams", config.DebridTorrin, torrinJobsPath + "/7", `{"file_name":"Movie.mkv","size":99}`, func(rows string) string {
			return `{"id":"7","info_hash":` + hash + `,"status":"complete","stream_urls":` + rows + `}`
		}, nil},
	} {
		read := func(t *testing.T, rows string) ([]KeepFile, error) {
			info, _ := LookupKind(a.kind)
			p, err := info.factory(config.DebridProvider{Kind: a.kind, APIKey: testKey}, keepReadOptions(func(r *http.Request) (int, string) {
				switch r.URL.Path {
				case a.request:
					return 200, a.answer(rows)
				case "/v4.1/magnet/status":
					return 200, wholeList(a.kind, magnet)
				case "/v4/magnet/files":
					return 200, ad("[" + adFile + "]")
				case "/cloud/status":
					return 200, `{"status":"downloaded"}`
				}
				t.Errorf("request %s %s", r.Method, r.URL.Path)
				return 500, ""
			}))
			if err != nil {
				t.Fatal(err)
			}
			return keepFiles(keepReadContext(t.Context()), p, testHash, "7")
		}
		t.Run(a.kind+"/"+a.name, func(t *testing.T) {
			whole := "[" + a.good + "]"
			if a.name == "links" {
				whole = "[" + a.good + `,"other"]` // one for each selected file
			}
			files, err := read(t, whole)
			if err != nil || len(files) == 0 {
				t.Fatalf("the whole list: %v %v", files, err)
			}
			// A size left out is unknown, and the list is still whole.
			unsized, err := read(t, noSize(whole))
			if err != nil || len(unsized) != len(files) || noSize(whole) != whole && unsized[len(files)-1].Size != 0 {
				t.Errorf("a file without a size: %v %v", unsized, err)
			}
			for _, odd := range slices.Concat([]string{"null", "{}", "[]", "7"}, a.odd) {
				for place, rows := range placed(a.good, odd) {
					if files, err := read(t, rows); err == nil || errors.Is(err, ErrGone) {
						t.Errorf("%s %s: %v %v", odd, place, files, err)
					}
				}
			}
			for _, none := range []string{"null", "{}", "7"} {
				if files, err := read(t, none); err == nil || errors.Is(err, ErrGone) {
					t.Errorf("%s for the array: %v %v", none, files, err)
				}
			}
		})
	}
}

// A lookup of one item reads every row of a list too: an unreadable one may
// be the item, so its absence is not known.
func TestKeepLookupBesideAnUnreadableRow(t *testing.T) {
	entry := `{"id":9,"type":"torrent","hash":"` + testHash + `"}`
	for _, odd := range oddRows {
		for place, rows := range placed(entry, odd) {
			t.Run(odd+" "+place, func(t *testing.T) {
				s, _ := obsService(t, []string{config.DebridTorBox}, func(string, *http.Request) (int, string) {
					return 200, wholeList(config.DebridTorBox, rows)
				})
				look := func(id string) KeepLookup {
					return s.LookupKeepItem(keepReadContext(t.Context()), "id-torbox", s.entries[0].accountFP(), ObservedQueue, id)
				}
				if got := look("9"); got.Answer != KeepPresent {
					t.Errorf("the entry it shows: %+v", got)
				}
				if got := look("8"); got.Answer != KeepUnknown || got.Err == nil || IsKeepNotQueued(got.Err) {
					t.Errorf("an entry it does not show: %+v", got)
				}
			})
		}
	}
}

// Every element keeps its place, so a pager counts the ones it cannot read.
func TestKeepRowsKeepTheirPlace(t *testing.T) {
	named := func(f *tbFile) bool { return f.Name != "" }
	rows, err := keepRows([]byte(`[{"name":"a"},null,{"name":7},{"name":"b","size":"x"},{"name":"c"}]`), named)
	if len(rows) != 5 || rows[0].Name != "a" || rows[1].Name+rows[2].Name+rows[3].Name != "" || rows[4].Name != "c" || !errors.Is(err, ErrListIncomplete) {
		t.Errorf("rows %v err %v", rows, err)
	}
	if rows, err := keepRows([]byte("[]"), named); rows == nil || len(rows) != 0 || err != nil {
		t.Errorf("an empty array: %v %v", rows, err)
	}
	// In a listing, a row with a field of another type keeps its identity
	// and has no known state; without its hash it has neither.
	row := `{"id":"1","hashString":"h","status":100%s}`
	listed, err := keepListedRows(fmt.Appendf(nil, "["+row+","+row+"]", "", `,"srvMaint":"x"`), keepDLNamed)
	if err != nil || len(listed) != 2 || listed[0].State != ObservedFinished || listed[1].State != ObservedUnknown || listed[1].Row.HashString != "h" {
		t.Errorf("rows with their identity: %+v err %v", listed, err)
	}
	for _, raw := range []string{"", "null", "{}", `"x"`, "[", "7"} {
		if rows, err := keepListedRows([]byte(raw), keepDLNamed); rows != nil || !errors.Is(err, ErrListIncomplete) {
			t.Errorf("a listing of %q: %v %v", raw, rows, err)
		}
		if rows, err := keepRows([]byte(raw), named); rows != nil || !errors.Is(err, ErrListIncomplete) {
			t.Errorf("%q: %v %v", raw, rows, err)
		}
	}
}
