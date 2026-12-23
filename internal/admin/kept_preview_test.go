package admin_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

// previewed has the fixture's kept episode, S1E2 of show 9, among the four
// stored episodes of a show whose second season was not loaded.
func (f *keptFixture) previewed() string {
	show := core.ShowKey(9)
	ep := func(season, episode int, at time.Time) core.ListedEpisode {
		return core.ListedEpisode{Key: core.EpisodeKey(9, season, episode), Season: season, Episode: episode, Title: "The Ferry", AirDate: at}
	}
	past := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	f.svc.Episodes = func(_ context.Context, key core.RatingKey) (core.EpisodeList, error) {
		if key != show {
			return core.EpisodeList{}, core.ErrNotFound
		}
		return core.EpisodeList{Show: show, Listed: true, Title: "Harbour Lane", Year: 2019, Order: core.EpisodeOrder{}.Normalized(),
			Seasons:  []core.ListedSeason{{Season: 0, Count: 1, Whole: true}, {Season: 1, Count: 3, Whole: true}, {Season: 2, Count: 6}},
			Episodes: []core.ListedEpisode{ep(0, 1, past), ep(1, 1, past), ep(1, 2, past), ep(1, 3, time.Now().AddDate(1, 0, 0))}}, nil
	}
	if _, err := f.db.ExecContext(f.t.Context(), `INSERT INTO catalog_titles(key,type,show_key,title,season,episode) VALUES(?,'episode',?,'The Ferry',1,2)`, int64(f.episode), int64(show)); err != nil {
		f.t.Fatal(err)
	}
	return "/" + show.String() + "/preview"
}

// The preview says what a policy would keep, a page at a time, and what is
// kept already. Nothing is written.
func TestKeptPreview(t *testing.T) {
	f := newKeptFixture(t)
	path := f.previewed()
	got := f.call("owner", "GET", path, 200)
	counts := got["counts"].(map[string]any)
	if got["title"] != "Harbour Lane" || got["year"] != 2019.0 || got["complete"] != false || got["total"] != 4.0 ||
		counts["included"] != 2.0 || counts["upcoming"] != 1.0 || counts["leftOut"] != 1.0 || counts["unknown"] != 6.0 || counts["kept"] != 1.0 {
		t.Fatalf("%v", got)
	}
	policy := got["policy"].(map[string]any)
	if policy["seasons"] != "all" || policy["future"] != true || policy["specials"] != false || policy["since"] != got["at"] {
		t.Fatalf("policy %v", policy)
	}
	if next := got["next"].(map[string]any); next["key"] != core.EpisodeKey(9, 1, 3).String() || next["airsAt"] == nil {
		t.Fatalf("next %v", next)
	}
	if s := got["seasons"].([]any)[2].(map[string]any); s["season"] != 2.0 || s["complete"] != false || s["episodes"] != 6.0 || s["unknown"] != 6.0 || s["chosen"] != true {
		t.Fatalf("season %v", s)
	}
	eps := got["episodes"].([]any)
	if e := eps[0].(map[string]any); e["state"] != "left-out" || e["why"] != "specials" || e["kept"] != nil || e["title"] != "The Ferry" {
		t.Fatalf("special %v", e)
	}
	kept, _ := eps[2].(map[string]any)["kept"].(map[string]any)
	if kept["mine"] != true || kept["keptByOthers"] != false || kept["state"] == nil || kept["keepId"] == nil {
		t.Fatalf("kept %v", kept)
	}

	got = f.call(f.manage, "GET", path+"?seasons=2,3&future=0&specials=1&season=1&page=2&limit=2&since=2021-01-01T00:00:00Z", 200)
	if eps := got["episodes"].([]any); len(eps) != 1 || got["total"] != 3.0 || eps[0].(map[string]any)["state"] != "left-out" || eps[0].(map[string]any)["why"] != "season" {
		t.Fatalf("season 1: %v", got)
	}
	if p := got["policy"].(map[string]any); len(p["seasons"].([]any)) != 2 || p["since"] != nil || len(got["seasons"].([]any)) != 4 {
		t.Fatalf("%v", got)
	}
	// A manager who has no part in the keep learns only that somebody has.
	got = f.call(f.manage, "GET", path+"?season=1", 200)
	if kept, _ = got["episodes"].([]any)[1].(map[string]any)["kept"].(map[string]any); kept["mine"] != false || kept["keptByOthers"] != true {
		t.Fatalf("kept by another %v", kept)
	}
	if got = f.call("owner", "GET", path+"?season=2", 200); got["total"] != 0.0 || len(got["episodes"].([]any)) != 0 {
		t.Fatalf("season 2: %v", got)
	}
	f.call("owner", "GET", path+"?page=9", 200)
	var n int
	if err := f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM keep_titles`).Scan(&n); err != nil || n != 3 {
		t.Fatal(n, err)
	}
}

func TestKeptPreviewRefusals(t *testing.T) {
	f := newKeptFixture(t)
	path := f.previewed()
	f.call("", "GET", path, 401)
	f.call(f.viewer, "GET", path, 401)
	if got := f.call(f.read, "GET", path, 403); keptCode(got) != "forbidden" {
		t.Fatal(got)
	}
	for _, key := range []core.RatingKey{f.film, f.episode, core.SeasonKey(9, 1)} {
		if got := f.call("owner", "GET", "/"+key.String()+"/preview", 400); keptCode(got) != "kind_not_supported" {
			t.Fatal(got)
		}
	}
	if got := f.call("owner", "GET", "/"+core.ShowKey(10).String()+"/preview", 404); keptCode(got) != "not_found" {
		t.Fatal(got)
	}
	for _, q := range []string{"seasons=", "seasons=0", "seasons=1,", "seasons=x", "seasons=1&seasons=2", "future=2", "future=true", "specials=-1",
		"since=yesterday", "seasons=1" + strings.Repeat(",2", 200), "season=-1", "page=0", "limit=101", "feeds=1",
		"seasons=%zz&future=0", "future=0;specials=1", "since=9999-12-31T23:59:59-10:00", "season=10000"} {
		if got := f.call("owner", "GET", path+"?"+q, 400); keptCode(got) != "invalid_request" {
			t.Fatal(q, got)
		}
	}
	spec := f.callAt("owner", "GET", "/ether/api/openapi.json", 200)
	if ops, _ := spec["paths"].(map[string]any)["/ether/api/kept/{key}/preview"].(map[string]any); ops["get"] == nil {
		t.Fatalf("reference misses the preview: %v", ops)
	}
}

// A kept show's seasons say how far each has come, and its history which season
// was searched.
func TestKeptPreviewProgress(t *testing.T) {
	f := newKeptFixture(t)
	path := f.previewed()
	ctx := t.Context()
	show, err := f.svc.KeepShow(ctx, keep.Principal{ID: 44, Owner: true}, core.ShowKey(9), nil)
	if err != nil {
		t.Fatal(err)
	}
	for done := false; !done; {
		if _, done, err = f.st.ReconcileShow(ctx, show.ID, f.svc.Episodes, 9); err != nil {
			t.Fatal(err)
		}
	}
	first := func() any {
		return f.call("owner", "GET", path, 200)["seasons"].([]any)[1].(map[string]any)["progress"]
	}
	if got := fmt.Sprint(first()); got != "map[held:0 state:queued wanted:2]" {
		t.Errorf("progress %s", got)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE keep_seasons SET waits='due',look_at=? WHERE show_key=?`, time.Date(2100, 1, 2, 0, 0, 0, 0, time.UTC).UnixMilli(), int64(core.ShowKey(9))); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(first()); got != "map[held:0 state:due until:2100-01-02T00:00:00Z wanted:2]" {
		t.Errorf("progress %s", got)
	}
	if _, err := f.db.ExecContext(ctx, `INSERT INTO keep_history(title_key,event,at,first_at,result,detail) VALUES(?,?,1,1,'answered','{"season":1}')`, int64(core.ShowKey(9)), keep.EventSeasonSearched); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(f.call("owner", "GET", "/"+core.ShowKey(9).String(), 200)["history"]); !strings.Contains(got, "event:season-searched") || !strings.Contains(got, "season:1") {
		t.Errorf("history %s", got)
	}
}
