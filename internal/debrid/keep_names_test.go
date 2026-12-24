package debrid

import (
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

// Each provider's names, by the field it lists them in. A row without a name or a
// hash is left out, one torrent under one name counts once, and two torrents may
// have the same name.
func TestKeepAccountNames(t *testing.T) {
	a, b, c := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	fill := strings.NewReplacer("$A", strings.ToUpper(a), "$B", b, "$C", c).Replace
	answers := map[string]map[string]string{
		config.DebridRealDebrid: {"/torrents": `[{"id":"1","hash":"$A","filename":"A.Film-GRP.mkv","status":"downloaded"},{"id":"2","hash":"$B","filename":"A.Show.S01-GRP","status":"downloaded"},
 {"id":"3","hash":"$C","filename":"a.show.s01-grp","status":"error"},{"id":"4","hash":"$A","filename":"A.Film-GRP","status":"downloaded"},{"id":"5","hash":"$C","filename":7,"status":"downloaded"}]`},
		config.DebridAllDebrid:  {"/v4.1/magnet/status": `{"status":"success","data":{"magnets":[{"id":1,"hash":"$A","filename":"A.Film-GRP.mkv","statusCode":4},{"id":2,"hash":"$B","filename":"A.Show.S01-GRP","statusCode":4},{"id":3,"hash":"$C","filename":"A.Show.S01-GRP","statusCode":4}]}}`},
		config.DebridTorBox:     {"/torrents/mylist": `{"success":true,"data":[{"id":1,"hash":"$A","name":"A.Film-GRP.mkv"},{"id":2,"hash":"$B","name":"A.Show.S01-GRP"},{"id":3,"hash":"$C","name":"A.Show.S01-GRP"}]}`},
		config.DebridDebridLink: {"/seedbox/list": `{"success":true,"value":[{"id":"1","hashString":"$A","name":"A.Film-GRP.mkv"},{"id":"2","hashString":"$B","name":"A.Show.S01-GRP"},{"id":"3","hashString":"$C","name":"A.Show.S01-GRP"}]}`},
		config.DebridOffcloud: {"/cloud/history": `[{"requestId":"1","originalLink":"magnet:?xt=urn:btih:$A","fileName":"A.Film-GRP.mkv"},{"requestId":"2","originalLink":"magnet:?xt=urn:btih:$B","fileName":"A.Show.S01-GRP"},
 {"requestId":"3","originalLink":"magnet:?xt=urn:btih:$C","fileName":"A.Show.S01-GRP"},{"requestId":"4","originalLink":"https://host.invalid/x","fileName":"x"}]`},
	}
	want := map[string][]string{"a.film-grp": {a}, "a.show.s01-grp": {b, c}}
	for kind, paths := range answers {
		t.Run(kind, func(t *testing.T) {
			s, _ := obsService(t, []string{kind}, func(_ string, r *http.Request) (int, string) { return 200, fill(paths[r.URL.Path]) })
			got := s.KeepAccountNames(t.Context())
			if len(got) != 1 || got[0].Err != nil || got[0].Kind != kind || got[0].ProviderID != "id-"+kind || !reflect.DeepEqual(got[0].Hashes, want) || got[0].Listed[b] != "A.Show.S01-GRP" || len(s.KeepCutLists()) != 0 {
				t.Errorf("got %+v", got)
			}
			s, _ = obsService(t, []string{kind}, nil)
			if got = s.KeepAccountNames(t.Context()); len(got) != 1 || got[0].Err != nil || len(got[0].Hashes) != 0 {
				t.Errorf("an empty account: %+v", got)
			}
			s, _ = obsService(t, []string{kind}, func(string, *http.Request) (int, string) { return 0, "" })
			if got = s.KeepAccountNames(t.Context()); len(got) != 1 || got[0].Err == nil {
				t.Errorf("an account that does not answer: %+v", got)
			}
		})
	}
}

// Torrin lists no names, and an account Keep cannot list is not asked.
func TestKeepAccountNamesAsksNoOther(t *testing.T) {
	s, asked := obsService(t, []string{config.DebridTorrin, config.DebridPremiumize}, nil)
	if got := s.KeepAccountNames(t.Context()); len(got) != 1 || got[0].Kind != config.DebridTorrin || got[0].Err != nil {
		t.Errorf("got %+v", got)
	}
	for kind, n := range asked {
		if n.Load() != 0 {
			t.Errorf("%s: %d requests", kind, n.Load())
		}
	}
}

// A list Debrid-Link gives only the start of names what it shows, and says so.
func TestKeepAccountNamesOfAnOpenList(t *testing.T) {
	row := `{"id":"1","hashString":"` + strings.Repeat("a", 40) + `","name":"A"}`
	s, _ := obsService(t, []string{config.DebridDebridLink}, func(string, *http.Request) (int, string) {
		return 200, `{"success":true,"value":[` + strings.Repeat(row+",", 99) + row + `]}`
	})
	got := s.KeepAccountNames(t.Context())
	if len(got) != 1 || got[0].Err != nil || len(got[0].Hashes) != 1 || !slices.Equal(s.KeepCutLists(), []string{got[0].ProviderID}) {
		t.Errorf("got %+v, cut %v", got, s.KeepCutLists())
	}
}
