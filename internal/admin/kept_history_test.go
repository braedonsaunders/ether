package admin_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/keep"
)

// One title's details carry its history to those who manage sources: the
// adds as attempts, every event as history, and who acted for the owner
// alone. Kinds this version does not know are passed on.
func TestKeptHistory(t *testing.T) {
	f := newKeptFixture(t)
	ctx := t.Context()
	aa, bb := strings.Repeat("a", 32), strings.Repeat("b", 32)
	insert := func(event, result, attempt, name string, hidden, at int, account, service string) {
		t.Helper()
		if _, err := f.db.ExecContext(ctx, `INSERT INTO keep_history(title_key,event,result,attempt,name,name_hidden,size,at,first_at,account,service,actor,detail,times) VALUES(?,?,?,?,?,?,9,?,1000,?,?,44,'{"found":3,"why":"best","repairedBy":"swap","userId":"x","sourceMissing":true}',2)`,
			int64(f.film), event, result, attempt, name, hidden, at, account, service); err != nil {
			t.Fatal(err)
		}
	}
	insert(keep.EventAddStarted, "", aa, "Film.A", 0, 2000, "deb-1", "realdebrid")
	insert(keep.EventAddEnded, "refused", aa, "Film.A", 0, 3000, "deb-1", "realdebrid")
	insert(keep.EventAddStarted, "", bb, "", 1, 4000, "deb-gone", "torbox")
	insert(keep.EventSearched, "no-release", "", "https://tracker.example/dl/9f8e7d?passkey=quokka", 0, 4500, "", "")
	insert("repaired", "half", "", "", 0, 5000, "", "")
	film := "/" + f.film.String()

	got := f.call(f.manage, "GET", film+"?details=1", 200)
	attempts, history := got["attempts"].([]any), got["history"].([]any)
	if len(attempts) != 2 || len(history) != 6 {
		t.Fatalf("%d attempts, %d events: %v", len(attempts), len(history), got)
	}
	unended, refused := attempts[0].(map[string]any), attempts[1].(map[string]any)
	if unended["result"] != "unknown" || unended["nameHidden"] != true || unended["name"] != keep.HiddenName || unended["account"] != "deb-gone" || unended["service"] != "TorBox" {
		t.Fatalf("without an end %v", unended)
	}
	if refused["result"] != "refused" || refused["name"] != "Film.A" || refused["size"] != 9.0 || refused["service"] != "Real-Debrid" || refused["accountName"] != "Home" {
		t.Fatalf("refused %v", refused)
	}
	if at, err := time.Parse(time.RFC3339, refused["at"].(string)); err != nil || at.UnixMilli() != 2000 {
		t.Fatalf("an attempt is told at %v: %v", refused["at"], err)
	}
	if refused["key"] != f.film.String() || refused["attempt"] != aa || refused["endAt"] == nil || unended["endAt"] != nil {
		t.Fatalf("refused %v, without an end %v", refused, unended)
	}
	if e := history[0].(map[string]any); e["repairedBy"] != "swap" || e["key"] != f.film.String() {
		t.Fatalf("later detail %v", e)
	}
	if e := history[0].(map[string]any); e["event"] != "repaired" || e["result"] != "half" || e["times"] != 2.0 || e["firstAt"] == nil {
		t.Fatalf("later kind %v", e)
	}
	// A name stored under an older rule is still not shown.
	if e := history[1].(map[string]any); e["nameHidden"] != true || strings.Contains(fmt.Sprint(got), "quokka") {
		t.Fatalf("a hidden name is shown: %v", got)
	}
	if s, _ := got["search"].(map[string]any); s["found"] != 3.0 || s["result"] != "no-release" || s["at"] == nil || s["sourceMissing"] != true || history[0].(map[string]any)["sourceMissing"] != nil {
		t.Fatalf("the last search %v", got["search"])
	}
	if strings.Contains(fmt.Sprint(got), "userId") {
		t.Fatalf("a manager sees who acted: %v", got)
	}
	if e := f.call("owner", "GET", film+"?details=1", 200)["history"].([]any)[5].(map[string]any); e["event"] != "kept" || e["reason"] != "owner" || e["result"] != nil || e["userId"] != 44.0 {
		t.Fatalf("the owner does not see who acted: %v", e)
	}
	for _, get := range []struct{ token, path string }{{f.read, film + "?details=1"}, {"owner", film}, {"owner", "?details=1"}} {
		if got := f.call(get.token, "GET", get.path, 200); got["history"] != nil || got["attempts"] != nil {
			t.Fatalf("%q carries the history: %v", get.path, got)
		}
	}
	// A title with nothing to tell has empty lists, not none.
	if _, err := f.db.ExecContext(ctx, `DELETE FROM keep_history`); err != nil {
		t.Fatal(err)
	}
	if got := f.call("owner", "GET", film+"?details=1", 200); len(got["history"].([]any)) != 0 || len(got["attempts"].([]any)) != 0 || got["search"] != nil {
		t.Fatal(got)
	}
}
