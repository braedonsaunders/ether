package admin_test

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

// requests sends a request with a body to /api/kept-requests.
func (f *keptFixture) requests(token, method, path, body string, want int) map[string]any {
	f.t.Helper()
	return f.callBody(token, method, "-requests"+path, body, want)
}

// asked has viewers ask for titles, one after another.
func (f *keptFixture) asked(viewer int64, titles ...core.RatingKey) {
	f.t.Helper()
	f.svc.MaySee = func(context.Context, int64, core.RatingKey) (bool, error) { return true, nil }
	if f.asks == nil { // each reading of the clock is a time of its own
		start := time.Now()
		f.asks = new(atomic.Int64)
		f.st.SetDatabaseClock(func(context.Context) (time.Time, error) {
			return start.Add(time.Duration(f.asks.Add(1)) * time.Millisecond), nil
		})
	}
	for _, key := range titles {
		if err := f.svc.Ask(f.t.Context(), viewer, key, keep.Asked{Via: "watchlist"}); err != nil {
			f.t.Fatal(err)
		}
	}
}

func rowsOf(got map[string]any) (out []map[string]any) {
	for _, r := range got["requests"].([]any) {
		out = append(out, r.(map[string]any))
	}
	return out
}

func TestKeptRequestsAPI(t *testing.T) {
	f := newKeptFixture(t)
	f.svc.Person = func(_ context.Context, id int64) (string, error) { return fmt.Sprint("viewer ", id), nil }
	film, show := core.MovieKey(301), core.ShowKey(302)
	if got := f.requests("owner", "GET", "?state=open", "", 200); got["open"] != 0.0 || len(rowsOf(got)) != 0 {
		t.Fatalf("before: %v", got)
	}
	f.asked(7, film, show)
	f.asked(8, film)
	f.svc.MaySee = func(_ context.Context, viewer int64, _ core.RatingKey) (bool, error) { return viewer != 8, nil }
	got := f.requests("owner", "GET", "?state=open", "", 200)
	rows := rowsOf(got)
	for i, want := range []any{nil, true} {
		if who := rows[0]["people"].([]any)[i].(map[string]any); who["cannotSee"] != want || got["off"] != nil {
			t.Errorf("person %d: %v, off: %v", i, who, got["off"])
		}
	}
	if got["open"] != 2.0 || len(rows) != 2 {
		t.Fatalf("open: %v", got)
	}
	people := rows[0]["people"].([]any)
	first := people[0].(map[string]any)
	if rows[0]["key"] != film.String() || rows[0]["kind"] != "movie" || rows[0]["title"] == nil || rows[0]["new"] != true || rows[0]["profile"] != "HD" || rows[0]["kept"] != nil || len(people) != 2 ||
		first["id"] != 7.0 || first["name"] != "viewer 7" || first["state"] != "open" || first["via"] != "watchlist" || first["shows"] != nil {
		t.Errorf("a film: %v", rows[0])
	}
	if wish := rows[1]["people"].([]any)[0].(map[string]any)["shows"].(map[string]any); wish["seasons"] != "all" || wish["future"] != true {
		t.Errorf("a show: %v", rows[1])
	}
	path := func(row map[string]any, what string) string { return fmt.Sprintf("/%.0f/%s", row["id"], what) }
	say := func(row map[string]any, more string) string {
		return fmt.Sprintf(`{"revision":%.0f%s}`, row["revision"], more)
	}

	f.requests("owner", "POST", "/seen", fmt.Sprintf(`{"ids":[%.0f]}`, rows[0]["id"]), 200)
	if rows := rowsOf(f.requests("owner", "GET", "?state=open", "", 200)); rows[0]["new"] != nil || rows[1]["new"] != true {
		t.Errorf("after one was seen: %v", rows)
	}
	for _, bad := range []string{`{"yes":true}`, `{"revision":1}`, say(rows[0], `,"yes":true,"word":"x"`), say(rows[0], `,"yes":false,"profile":"HD"`), say(rows[0], `,"yes":true,"more":1`),
		say(rows[1], `,"yes":true,"shows":{"seasons":"none","future":false}`), say(rows[1], `,"yes":true,"shows":{"seasons":[0]}`)} {
		f.requests("owner", "POST", path(rows[0], "answer"), bad, 400)
	}
	if got := f.requests("owner", "POST", path(rows[0], "answer"), `{"revision":99,"yes":true}`, 409); keptCode(got) != "changed" {
		t.Errorf("another revision: %v", got)
	}
	if got := f.requests("owner", "POST", "/99/answer", `{"revision":1,"yes":true}`, 404); keptCode(got) != "not_found" {
		t.Errorf("no request: %v", got)
	}
	// With Keep off there is a no, and no yes.
	f.off = true
	if got := f.requests("owner", "POST", path(rows[0], "answer"), say(rows[0], `,"yes":true`), 409); keptCode(got) != "keep_off" {
		t.Errorf("yes with Keep off: %v", got)
	}
	if got := f.requests("owner", "GET", "?state=open", "", 200); got["off"] != true {
		t.Errorf("with Keep off: %v", got)
	}
	f.requests("owner", "POST", path(rows[0], "answer"), say(rows[0], `,"yes":false,"word":"too long"`), 200)
	f.off = false
	f.requests(f.manage, "POST", path(rows[1], "answer"), say(rows[1], `,"yes":true,"shows":{"seasons":[1],"future":false}`), 200)
	got = f.requests("owner", "GET", "?state=answered", "", 200)
	done := rowsOf(got)
	if got["open"] != 0.0 || len(done) != 2 || done[0]["key"] != show.String() || done[0]["kept"] == nil || done[1]["kept"] != nil {
		t.Fatalf("answered: %v", got)
	}
	no := done[1]["people"].([]any)[0].(map[string]any)
	if no["state"] != "declined" || no["word"] != "too long" || no["answeredBy"] != 44.0 {
		t.Errorf("a no: %v", no)
	}
	if got := f.requests("owner", "POST", path(done[1], "allow"), "", 200); got["allowed"] != true {
		t.Errorf("allowed: %v", got)
	}
	f.requests("owner", "POST", path(done[1], "allow"), "", 404)

	// A yes for a title that is not in the catalogue says so.
	f.asked(7, core.MovieKey(404))
	gone := rowsOf(f.requests("owner", "GET", "?state=open", "", 200))[0]
	for _, yes := range []string{`,"yes":true`, `,"yes":true,"profile":"HD"`} {
		if got := f.requests("owner", "POST", path(gone, "answer"), say(gone, yes), 409); keptCode(got) != "unknown_title" {
			t.Errorf("a title there is none of, %s: %v", yes, got)
		}
	}
}

func TestKeptRequestPages(t *testing.T) {
	f := newKeptFixture(t)
	var want []string
	for n := range int64(5) {
		f.asked(7, core.MovieKey(310+n))
		want = append(want, core.MovieKey(310+n).String())
	}
	var got []string
	for after := ""; ; {
		page := f.requests(f.read, "GET", "?state=open&limit=2"+after, "", 200)
		for _, row := range rowsOf(page) {
			got = append(got, row["key"].(string))
		}
		next, more := page["next"].(string)
		if !more {
			break
		}
		after = "&after=" + next
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("walked %v, want %v", got, want)
	}
	for _, q := range []string{"", "?state=declined", "?state=open&limit=0", "?state=open&limit=101", "?state=open&after=1", "?state=open&after=x.1", "?state=open&state=open", "?state=open&x=1"} {
		f.requests("owner", "GET", q, "", 400)
	}
}

// Every route is for the owner and for those who keep titles; whoever may only look reads,
// without who asks, and a viewer has none of it.
func TestKeptRequestRoutesPermissions(t *testing.T) {
	f := newKeptFixture(t)
	f.svc.Person = func(_ context.Context, id int64) (string, error) { return "somebody", nil }
	f.asked(7, core.MovieKey(301))
	routes := map[string][2]string{
		"GET /api/kept-requests":              {"?state=open", ""},
		"POST /api/kept-requests/seen":        {"/seen", `{"ids":[1]}`},
		"POST /api/kept-requests/{id}/answer": {"/1/answer", `{"revision":2,"yes":false}`},
		"POST /api/kept-requests/{id}/allow":  {"/1/allow", ""},
	}
	code, err := os.ReadFile("admin.go")
	if err != nil {
		t.Fatal(err)
	}
	mounted := regexp.MustCompile(`api\("(([A-Z]+) /api/kept-requests[^"]*)"`).FindAllStringSubmatch(string(code), -1)
	if len(mounted) != len(routes) {
		t.Errorf("%d routes, %d looked at", len(mounted), len(routes))
	}
	for _, m := range mounted {
		r, ok := routes[m[1]]
		if !ok {
			t.Errorf("%s is not looked at here", m[1])
			continue
		}
		reads := 403
		if m[2] == "GET" {
			reads = 200
		}
		f.requests(f.viewer, m[2], r[0], r[1], 401)
		f.requests(f.read, m[2], r[0], r[1], reads)
		f.requests(f.manage, m[2], r[0], r[1], 200)
	}
	who := rowsOf(f.requests(f.read, "GET", "?state=answered", "", 200))
	if len(who) != 0 { // allowed again, so nobody is left
		t.Errorf("answered: %v", who)
	}
	f.asked(7, core.MovieKey(301))
	person := rowsOf(f.requests(f.manage, "GET", "?state=open", "", 200))[0]["people"].([]any)[0].(map[string]any)
	if person["id"] != nil || person["name"] != nil {
		t.Errorf("without the right to see viewers: %v", person)
	}
}
