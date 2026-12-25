package admin_test

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/keep"
)

// A title kept in two versions is one keep: each version is a title of it with its name
// and profile, the keep says how many are ready, and an event names its version. A title
// in one version reads as it did.
func TestKeptVersions(t *testing.T) {
	f := newKeptFixture(t)
	path := "/" + f.waiting.String() + "?details=1"
	first := func(m map[string]any) map[string]any { return m["keeps"].([]any)[0].(map[string]any) }
	before := first(f.call("owner", "GET", path, 200))
	if before["versions"] != nil || len(before["titles"].([]any)) != 1 || before["titles"].([]any)[0].(map[string]any)["version"] != nil {
		t.Errorf("in one version: %v", before)
	}
	listed := len(f.call("owner", "GET", "", 200)["keeps"].([]any))
	owner := keep.Principal{ID: 1, Owner: true}
	if err := (keep.Service{Store: f.st}).SetVersions(t.Context(), owner, f.waiting, []keep.Version{{ID: keep.AutoSlot, Profile: before["profile"].(string)}, {ID: "uhd", Profile: "4K"}}); err != nil {
		t.Fatal(err)
	}
	got := f.call("owner", "GET", path, 200)
	k := first(got)
	titles := k["titles"].([]any)
	if len(got["keeps"].([]any)) != 1 || len(titles) != 2 || k["keepId"] != before["keepId"] || k["profile"] != before["profile"] {
		t.Fatalf("in two versions: %v", k)
	}
	if one, two := titles[0].(map[string]any), titles[1].(map[string]any); one["version"] != nil || one["profile"] != nil || two["version"] != "uhd" || two["profile"] != "4K" || two["key"] != one["key"] {
		t.Errorf("titles %v", titles)
	}
	if v, ok := k["versions"].(map[string]any); !ok || v["of"] != 2.0 || v["ready"] != 0.0 || v["status"] == nil {
		t.Errorf("versions %v", k["versions"])
	}
	if e := got["history"].([]any)[0].(map[string]any); e["event"] != keep.EventVersionOn || e["version"] != "uhd" {
		t.Errorf("the newest event %v", e)
	}
	// Whom its own profile leaves to ask is each version's own question, and the last
	// search names the version it was for.
	var further int64
	if err := f.db.QueryRowContext(t.Context(), `SELECT id FROM keep_titles WHERE title_key=? AND version_of IS NOT NULL`, f.waiting).Scan(&further); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.AddJob(t.Context(), keep.Job{KeepID: further, Kind: keep.JobAdd}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(t.Context(), `UPDATE keep_jobs SET status='waiting',outcome='no-release',reason='' WHERE title_key=?`, f.waiting); err != nil {
		t.Fatal(err)
	}
	for _, version := range []string{"", "uhd"} {
		if _, err := f.db.ExecContext(t.Context(), `INSERT INTO keep_history(title_key,event,result,at,first_at,detail,times,version) VALUES(?,?,'no-release',?,1000,'{}',1,?)`, int64(f.waiting), keep.EventSearched, time.Now().Add(time.Hour).UnixMilli()+int64(len(version)), version); err != nil {
			t.Fatal(err)
		}
		f.svc.NoSources = func(profile string) bool { return (profile == "4K") == (version == "uhd") }
		got := f.call("owner", "GET", path, 200)
		for i, row := range first(got)["titles"].([]any) {
			if row := row.(map[string]any); row["state"] != "not-held/no-release" || (row["noSources"] == true) != ((i == 1) == (version == "uhd")) {
				t.Errorf("%q has nobody to ask, title %d: %v, %v", version, i, row["state"], row["noSources"])
			}
		}
		if s := got["search"].(map[string]any); version == "" && s["version"] != nil || version != "" && s["version"] != version {
			t.Errorf("the last search was for %q: %v", version, s)
		}
	}
	if now := len(f.call("owner", "GET", "", 200)["keeps"].([]any)); now != listed {
		t.Errorf("the page has %d keeps, had %d", now, listed)
	}
}
