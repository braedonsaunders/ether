package admin_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/admins"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

// lists sends a request with a body to /api/kept-lists.
func (f *keptFixture) lists(token, method, path, body string, want int) map[string]any {
	f.t.Helper()
	return f.callBody(token, method, "-lists"+path, body, want)
}

func TestKeptListsAPI(t *testing.T) {
	f := newKeptFixture(t)
	has := []core.RatingKey{f.film, core.MovieKey(71), core.MovieKey(72)}
	missing := []keep.ListNeed{keep.ListNeedFeed}
	f.svc.Episodes = func(context.Context, core.RatingKey) (core.EpisodeList, error) {
		return core.EpisodeList{}, core.ErrNotFound
	}
	f.svc.ReadSource = func(_ context.Context, source string) (keep.ListReading, error) {
		if source != "collection:1" {
			return keep.ListReading{}, fmt.Errorf("%w: %w", keep.ErrListUnread, core.ErrNotFound)
		}
		return keep.ListReading{Titles: has}, nil
	}
	f.svc.ListNeeds = func(context.Context) ([]keep.ListNeed, error) { return missing, nil }

	const choice, seen = `{"source":"collection:1","first":2,"shows":{"seasons":"none","future":true}}`, `{"source":"collection:1","seen":3}`
	again := func(list map[string]any, more string) string {
		return fmt.Sprintf(`{"source":"collection:1","seen":3,"revision":%.0f%s}`, list["revision"], more)
	}
	got := f.lists("owner", "POST", "/preview", choice, 200)
	films := got["films"].(map[string]any)
	if got["titles"] != 3.0 || got["counts"] != 2.0 || films["counts"] != 2.0 || films["kept"] != 1.0 || films["held"] != 1.0 || got["days"] != 0.0 {
		t.Fatalf("preview %v", got)
	}
	if got := f.lists("owner", "GET", "", "", 200); got["ready"] != false || len(got["missing"].([]any)) != 1 || len(got["lists"].([]any)) != 0 {
		t.Fatalf("before: %v", got)
	}
	if got := f.lists("owner", "PUT", "", seen, 409); keptCode(got) != "lists_not_ready" {
		t.Fatalf("without a feed: %v", got)
	}
	missing = nil
	f.svc.ViewerOf = func(string) int64 { return 7 }
	for _, c := range []struct{ method, path, body string }{{"POST", "/preview", choice}, {"PUT", "", seen}} {
		if got := f.lists(f.manage, c.method, c.path, c.body, 403); !strings.Contains(fmt.Sprint(got), "Viewers and Library permission") {
			t.Errorf("%s of another viewer's watchlist: %v", c.method, got)
		}
	}
	f.svc.ViewerOf = nil
	list := f.lists(f.manage, "PUT", "", seen, 200)["list"].(map[string]any)
	if list["on"] != true || list["source"] != "collection:1" || list["first"] != 0.0 || list["shows"].(map[string]any)["seasons"] != "all" || list["titles"].(map[string]any)["waiting"] != 3.0 {
		t.Fatalf("switched on: %v", list)
	}
	// Whoever has the page from before it was on, or from before the last change, is told.
	if got := f.lists("owner", "PUT", "", seen, 409); keptCode(got) != "changed" {
		t.Fatalf("without a revision: %v", got)
	}
	old := again(list, "")
	list = f.lists("owner", "PUT", "", again(list, `,"shows":{"seasons":"none","future":true}`), 200)["list"].(map[string]any)
	if got := f.lists("owner", "PUT", "", old, 409); keptCode(got) != "changed" {
		t.Fatalf("with an old revision: %v", got)
	}
	// What is said of a show can be sent back.
	shows, err := json.Marshal(list["shows"])
	if err != nil {
		t.Fatal(err)
	}
	if list = f.lists("owner", "PUT", "", again(list, `,"shows":`+string(shows)), 200)["list"].(map[string]any); list["shows"].(map[string]any)["seasons"] != "none" {
		t.Fatalf("the same choice again: %v", list)
	}
	id := fmt.Sprintf("/%.0f", list["id"])
	if got := f.lists(f.read, "GET", "", "", 200); got["ready"] != true || len(got["lists"].([]any)) != 1 {
		t.Fatalf("for a reader: %v", got)
	}

	for range 30 {
		has = append(has, core.MovieKey(int64(100+len(has))))
	}
	if got := f.lists("owner", "PUT", "", again(list, ""), 409); keptCode(got) != "list_changed" {
		t.Fatalf("a list that grew: %v", got)
	}
	if got := f.lists("owner", "POST", id+"/answer", `{"revision":99,"yes":true}`, 409); keptCode(got) != "changed" {
		t.Fatalf("an old question: %v", got)
	}
	// Two of them ask, and what is held of the third is not wanted any more.
	for _, q := range []string{
		`UPDATE keep_list_titles SET state='asking' WHERE title_key<>?`,
		`UPDATE keep_list_titles SET state='left' WHERE title_key=?`,
		`INSERT INTO keep_reasons(keep_id,reason,source,created_at) SELECT k.id,'left',CAST(l.id AS TEXT),0 FROM keep_titles k,keep_lists l WHERE k.title_key=?`,
	} {
		if _, err := f.db.ExecContext(t.Context(), q, int64(f.film)); err != nil {
			t.Fatal(err)
		}
	}
	are := func(want map[string]any) {
		t.Helper()
		if got := f.lists("owner", "GET", "", "", 200)["lists"].([]any)[0].(map[string]any)["titles"]; !reflect.DeepEqual(got, want) {
			t.Fatalf("its titles: %v, want %v", got, want)
		}
	}
	are(map[string]any{"asking": 2.0, "left": 1.0})
	f.lists("owner", "POST", id+"/answer", fmt.Sprintf(`{"revision":%.0f,"yes":false}`, list["revision"]), 200)
	are(map[string]any{"stopped": 2.0, "left": 1.0})
	if got := f.lists("owner", "POST", id+"/let-go", "", 200); got["letGo"] != 1.0 {
		t.Fatalf("let go: %v", got)
	}
	if got := f.lists("owner", "POST", id+"/let-go", "", 200); got["letGo"] != 0.0 {
		t.Fatalf("let go again: %v", got)
	}
	f.lists("owner", "DELETE", id, "", 200)
	if got := f.lists("owner", "GET", "", "", 200)["lists"].([]any)[0].(map[string]any); got["on"] != false {
		t.Fatalf("switched off: %v", got)
	}

	for _, path := range []string{"/preview", ""} {
		method, body := "POST", `{"source":"collection:2"}`
		if path == "" {
			method, body = "PUT", `{"source":"collection:2","seen":0}`
		}
		if got := f.lists("owner", method, path, body, 409); keptCode(got) != "list_unread" {
			t.Errorf("%s of an unknown source: %v", method, got)
		}
	}
	for _, c := range []struct{ method, path, body string }{
		{"POST", "/preview", ``}, {"POST", "/preview", `{}`}, {"POST", "/preview", seen}, {"POST", "/preview", `{"source":"collection:1","first":-1}`},
		{"POST", "/preview", `{"source":"collection:1","shows":{"seasons":[1]}}`}, {"POST", "/preview", `{"source":"collection:1","more":1}`},
		{"POST", "/preview", `{"source":"collection:1","revision":1}`}, {"PUT", "", choice}, {"PUT", "?a=1", seen}, {"DELETE", "/x", ""}, {"DELETE", id, `{}`}, {"POST", id + "/answer", `{"yes":true}`}, {"POST", id + "/answer", `{"revision":1}`},
	} {
		if got := f.lists("owner", c.method, c.path, c.body, 400); keptCode(got) != "invalid_request" {
			t.Errorf("%s %s %s: %v", c.method, c.path, c.body, got)
		}
	}
	for _, path := range []string{"/99", "/99/let-go"} {
		method := http.MethodDelete
		if strings.HasSuffix(path, "go") {
			method = http.MethodPost
		}
		if got := f.lists("owner", method, path, "", 404); keptCode(got) != "not_found" {
			t.Errorf("%s: %v", path, got)
		}
	}
	for _, c := range []struct{ method, path, body string }{{"PUT", "", seen}, {"POST", "/preview", choice}, {"DELETE", id, ""}, {"POST", id + "/answer", `{"revision":1,"yes":true}`}, {"POST", id + "/let-go", ""}} {
		f.lists(f.read, c.method, c.path, c.body, 403)
	}
	f.lists(f.viewer, "GET", "", "", 401)
}

// Switched off, no list is switched on, changed or answered for. One can still be
// read, previewed, switched off and have its titles let go.
func TestKeptListsOff(t *testing.T) {
	f := newKeptFixture(t)
	f.svc.Episodes = func(context.Context, core.RatingKey) (core.EpisodeList, error) {
		return core.EpisodeList{}, core.ErrNotFound
	}
	f.svc.ReadSource = func(context.Context, string) (keep.ListReading, error) {
		return keep.ListReading{Titles: []core.RatingKey{f.film}}, nil
	}
	f.svc.ListNeeds = func(context.Context) ([]keep.ListNeed, error) { return nil, nil }
	const seen = `{"source":"collection:1","seen":1}`
	list := f.lists("owner", "PUT", "", seen, 200)["list"].(map[string]any)
	id := fmt.Sprintf("/%.0f", list["id"])
	f.off = true
	for _, c := range []struct{ method, path, body string }{{"PUT", "", seen}, {"POST", id + "/answer", `{"revision":1,"yes":true}`}} {
		if got := f.lists("owner", c.method, c.path, c.body, 409); keptCode(got) != "keep_off" {
			t.Errorf("%s %s: %v", c.method, c.path, got)
		}
	}
	f.lists(f.read, "GET", "", "", 200)
	f.lists("owner", "POST", "/preview", `{"source":"collection:1"}`, 200)
	f.lists("owner", "POST", id+"/let-go", "", 200)
	f.lists("owner", "DELETE", id, "", 200)
	if got := f.lists("owner", "GET", "", "", 200)["lists"].([]any)[0].(map[string]any); got["on"] != false {
		t.Errorf("still on: %v", got)
	}
}

// The caller's wish ends with those of lists and requests, another person's stays.
func TestKeptStop(t *testing.T) {
	f := newKeptFixture(t)
	path := "/" + f.film.String()
	f.callBody(f.read, "DELETE", path+"?for=all", "", 403)
	for _, q := range []string{"?for=", "?for=me", "?for=all&x=1", "?for=all&for=all"} {
		f.callBody("owner", "DELETE", path+q, "", 400)
	}
	f.callBody(f.manage, "DELETE", path+"?for=all", "", 404) // only the owner keeps it
	if got := f.callBody("owner", "DELETE", path+"?for=all", "", 200); got["removed"] != true || got["stillKept"] != false {
		t.Fatalf("%v", got)
	}
	f.callBody("owner", "DELETE", "/"+core.ShowKey(9).String()+"?for=all", "", 404)
	f.callBody("owner", "DELETE", "/"+core.SeasonKey(9, 1).String()+"?for=all", "", 400)
}

// A watchlist as a list is for those who may see and change its viewer in the console:
// the owner's is for the owner alone, and an administrator's is changed by the owner.
func TestKeptWatchlistOfWhom(t *testing.T) {
	ctx, f := t.Context(), newKeptFixture(t)
	const all = "sources.manage viewers.manage library.view"
	token := f.as("asks", all)
	f.as("administrator", "sources.view")
	id := func(name string) (id int64) {
		t.Helper()
		if err := f.db.QueryRowContext(ctx, `SELECT id FROM auth_users WHERE username=?`, name).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	const owner = 44
	roles := admins.NewStore(f.db)
	viewer := func(_ context.Context, id int64) (*core.User, error) {
		return &core.User{ID: id, IsOwner: id == owner}, nil
	}
	f.svc.MayTarget = func(ctx context.Context, id int64, change bool) bool {
		return admin.MayTarget(ctx, viewer, roles, id, change)
	}
	f.svc.ViewerOf = func(source string) int64 {
		id, _ := strconv.ParseInt(strings.TrimPrefix(source, "watchlist:"), 10, 64)
		return id
	}
	f.svc.ListNeeds = func(context.Context) ([]keep.ListNeed, error) { return nil, nil }
	f.svc.Episodes = func(context.Context, core.RatingKey) (core.EpisodeList, error) {
		return core.EpisodeList{}, core.ErrNotFound
	}
	f.svc.ReadSource = func(context.Context, string) (keep.ListReading, error) {
		return keep.ListReading{Titles: []core.RatingKey{f.film}, Stamp: keep.ListStamp{"a": "1"}, Settled: true}, nil
	}

	// Every route there is, with a body it takes; %[1]s is the source, %[2]s the list.
	routes := map[string]struct {
		path, body string
		change     bool
	}{
		"POST /api/kept-lists/preview":     {"/preview", `{"source":"%[1]s"}`, true},
		"PUT /api/kept-lists":              {"", `{"source":"%[1]s","seen":1,"revision":99}`, true},
		"POST /api/kept-lists/{id}/answer": {"/%[2]s/answer", `{"revision":99,"yes":true}`, true},
		"POST /api/kept-lists/{id}/let-go": {"/%[2]s/let-go", "", true},
		"DELETE /api/kept-lists/{id}":      {"/%[2]s", "", true},
	}
	code, err := os.ReadFile("admin.go")
	if err != nil {
		t.Fatal(err)
	}
	mounted := regexp.MustCompile(`api\("([A-Z]+ /api/kept-lists[^"]*)"`).FindAllStringSubmatch(string(code), -1)
	for _, m := range mounted {
		if _, ok := routes[m[1]]; !ok && m[1] != "GET /api/kept-lists" { // the overview, below
			t.Errorf("%s is not looked at here", m[1])
		}
	}
	if len(mounted) != len(routes)+1 {
		t.Errorf("%d routes, %d looked at", len(mounted), len(routes))
	}

	for _, c := range []struct {
		whose        string
		id           int64
		sees, change bool
	}{
		{"the owner", owner, false, false},
		{"another administrator", id("administrator"), true, false},
		{"a viewer", id("ordinary"), true, true},
		{"their own", id("asks"), true, true},
	} {
		source := fmt.Sprint("watchlist:", c.id)
		list := f.lists("owner", "PUT", "", fmt.Sprintf(`{"source":%q,"seen":1}`, source), 200)["list"].(map[string]any)
		listID := fmt.Sprintf("%.0f", list["id"])
		got := fmt.Sprint(f.lists(token, "GET", "", "", 200)["lists"])
		if strings.Contains(got, source+" ") != c.sees {
			t.Errorf("the overview with the list of %s: %s", c.whose, got)
		}
		// The history of a title says which list kept it, as far as that may be seen.
		if _, err := f.db.ExecContext(ctx, `INSERT INTO keep_history(title_key,event,at,first_at,actor,detail,list_id,asked_by,approved_by) VALUES(?,'kept',1,1,0,'{"reason":"list"}',CAST(? AS BIGINT),0,44)`, int64(f.film), listID); err != nil {
			t.Fatal(err)
		}
		event := func(token string) map[string]any {
			return f.call(token, "GET", "/"+f.film.String()+"?details=1", 200)["history"].([]any)[0].(map[string]any)
		}
		if e := event(token); (e["listId"] == list["id"]) != c.sees || (e["listId"] == nil) == c.sees || e["approvedBy"] != nil {
			t.Errorf("the history of a title of the list of %s: %v", c.whose, e)
		}
		if e := event("owner"); e["listId"] != list["id"] || e["approvedBy"] != 44.0 {
			t.Errorf("the owner reads %v", e)
		}
		for route, r := range routes {
			method, _, _ := strings.Cut(route, " ")
			fill := strings.NewReplacer("%[1]s", source, "%[2]s", listID)
			may, byID := c.sees && (c.change || !r.change), strings.Contains(route, "{id}")
			rq := req(method, "/ether/api/kept-lists"+fill.Replace(r.path), fill.Replace(r.body))
			rq.Header.Set("Authorization", "Bearer "+token)
			res := serve(f.h, rq)
			refused := res.Code == 403 || res.Code == 404
			if refused == may || !may && byID && !c.sees && res.Code != 404 {
				t.Errorf("%s of the list of %s: %d %s", route, c.whose, res.Code, res.Body)
			}
		}
	}
}
