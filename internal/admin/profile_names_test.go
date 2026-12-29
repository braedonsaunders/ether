package admin_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/store"
)

// namesFixture has the profiles HD, 4K and Spare. The film and the waiting film are
// kept with HD, the episode with 4K.
func namesFixture(t *testing.T) *keptFixture {
	f := newKeptFixture(t)
	f.exec(`UPDATE keep_titles SET profile='HD'`)
	f.exec(`UPDATE keep_titles SET profile='4K' WHERE title_key=?`, int64(f.episode))
	if err := f.cfg.Update(func(c *config.Config) error {
		p := c.Quality.Profiles[0]
		p.Import = nil
		c.Quality.Profiles, c.Quality.Rules = nil, nil
		for _, name := range []string{"HD", "4K", "Spare"} {
			p.Name = name
			c.Quality.Profiles = append(c.Quality.Profiles, p)
		}
		c.Quality.Default, c.Quality.DefaultAway = "HD", ""
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	leads := func(name string) bool {
		q := f.cfg.Read().Quality
		_, ok := core.FindProfile(q.Profiles, name)
		return ok || slices.ContainsFunc(q.Leading(), func(p config.FormerProfile) bool { return p.From == name })
	}
	f.st.SetProfiles(leads)
	return f
}

func (f *keptFixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.db.ExecContext(f.t.Context(), query, args...); err != nil {
		f.t.Fatal(err)
	}
}

// has is the profile of each kept title, by key.
func (f *keptFixture) has() string {
	f.t.Helper()
	var out []string
	for _, key := range []core.RatingKey{f.film, f.waiting, f.episode} {
		k, err := f.st.Find(f.t.Context(), key, keep.ScopeTitle, keep.AutoSlot)
		if err != nil {
			f.t.Fatal(err)
		}
		out = append(out, k.Profile)
	}
	return strings.Join(out, " ")
}

// save sends the profiles by name, with what else the body has, by the way of a section
// or of the whole document.
func (f *keptFixture) save(whole bool, want int, more string, names ...string) map[string]any {
	f.t.Helper()
	q := f.cfg.Clone().Quality
	p := q.Profiles[0]
	list := []core.QualityProfile{}
	for _, name := range names {
		p.Name = name
		list = append(list, p)
	}
	raw, err := json.Marshal(list)
	if err != nil {
		f.t.Fatal(err)
	}
	body, target := `{"profiles":`+string(raw)+more+`}`, "/ether/api/config/quality"
	if whole {
		target = "/ether/api/config"
		got := map[string]json.RawMessage{}
		decode(f.t, putJSON(f.t, f.h, "GET", target, "", "owner", 200), &got)
		if got["config"] != nil {
			doc := map[string]json.RawMessage{}
			if err := json.Unmarshal(got["config"], &doc); err != nil {
				f.t.Fatal(err)
			}
			got = doc
		}
		section := map[string]json.RawMessage{}
		if err := json.Unmarshal(got["quality"], &section); err != nil {
			f.t.Fatal(err)
		}
		delete(section, "formerProfiles") // an older client
		if err := json.Unmarshal([]byte(body), &section); err != nil {
			f.t.Fatal(err)
		}
		got["quality"], _ = json.Marshal(section)
		b, _ := json.Marshal(got)
		body = string(b)
	}
	out := map[string]any{}
	decode(f.t, putJSON(f.t, f.h, "PUT", target, body, "owner", want), &out)
	return out
}

// A profile that kept titles have goes only with a word of what they get, by each way
// of a save, and then they have it.
func TestProfileNamesOfKeptTitles(t *testing.T) {
	for _, whole := range []bool{false, true} {
		t.Run(fmt.Sprint("whole ", whole), func(t *testing.T) {
			f := namesFixture(t)
			// What nobody keeps anything with goes without a word.
			f.save(whole, 200, "", "HD", "4K")

			// An older console renames, and removes: refused in words, with the numbers.
			for _, names := range [][]string{{"Full HD", "4K"}, {"4K"}} {
				got := f.save(whole, 409, `,"default":"4K"`, names...)
				e := got["error"].(map[string]any)
				if want := `[map[imports:0 name:HD shows:0 titles:2]]`; e["code"] != "profile_in_use" || fmt.Sprint(e["profiles"]) != want || !strings.Contains(e["message"].(string), `"HD" (2 films and episodes)`) {
					t.Errorf("%v", e)
				}
			}
			if len(f.cfg.Read().Quality.Profiles) != 2 || f.has() != "HD HD 4K" {
				t.Fatal("a refused save changed something:", f.has())
			}

			// Renamed: the default follows, though the client left it.
			got := f.save(whole, 200, `,"formerProfiles":[{"from":"HD","to":"Full HD"}]`, "Full HD", "4K")
			if f.has() != "Full HD Full HD 4K" || got["profilesFollow"] != nil {
				t.Error(f.has(), got["profilesFollow"])
			}
			q := f.cfg.Read().Quality
			if want := []config.FormerProfile{{From: "HD", To: "Full HD", Renamed: true}}; !slices.Equal(q.FormerProfiles, want) || q.Default != "Full HD" {
				t.Errorf("%+v, default %s", q.FormerProfiles, q.Default)
			}
			// Removed: its titles get the other one. The entries stay without being sent.
			f.save(whole, 200, `,"formerProfiles":[{"from":"Full HD","to":"4K"}]`, "4K")
			f.save(whole, 200, "", "4K", "New")
			if want := []config.FormerProfile{{From: "Full HD", To: "4K"}, {From: "HD", To: "4K"}}; f.has() != "4K 4K 4K" || !slices.Equal(f.cfg.Read().Quality.FormerProfiles, want) {
				t.Errorf("%s, %+v", f.has(), f.cfg.Read().Quality.FormerProfiles)
			}
			// It leads nowhere.
			for _, entry := range []string{`{"from":"New","to":"Nowhere"}`, `{"from":"4K","to":"New"}`} {
				got := f.save(whole, 400, `,"formerProfiles":[`+entry+`]`, "4K")
				if !strings.Contains(fmt.Sprint(got), "quality.formerProfiles[0].") {
					t.Errorf("%s: %v", entry, got)
				}
			}
		})
	}
}

// What a crash, a failed write or a slower writer leaves between the settings and the
// database.
func TestProfileNamesBrokenOff(t *testing.T) {
	f := namesFixture(t)
	if store.DialectOf(f.db) == store.Postgres {
		t.Skip("its triggers are SQLite's")
	}
	fails := func(on bool) {
		if on {
			f.exec(`CREATE TRIGGER no_move BEFORE UPDATE OF profile ON keep_titles BEGIN SELECT RAISE(ABORT,'no'); END`)
		} else {
			f.exec(`DROP TRIGGER no_move`)
		}
	}
	fails(true)
	got := f.save(false, 200, `,"formerProfiles":[{"from":"HD","to":"Full HD"}]`, "Full HD", "4K")
	if got["profilesFollow"] != true || f.has() != "HD HD 4K" {
		t.Fatal(got["profilesFollow"], f.has())
	}
	// The name leads on, so it is no trouble, and it cannot be given to another profile
	// before its titles have left it.
	if got := f.call("owner", "GET", "?attention=1", 200); got["attentionProfiles"] != 0.0 {
		t.Error("told of it:", got["attentionProfiles"])
	}
	if e := f.save(false, 503, "", "Full HD", "4K", "HD"); keptCode(e) != "profile_use_unknown" {
		t.Error(e)
	}
	fails(false)
	f.save(false, 200, "", "Full HD", "4K", "HD")
	if f.has() != "Full HD Full HD 4K" || len(f.cfg.Read().Quality.FormerProfiles) != 0 {
		t.Errorf("%s, %+v", f.has(), f.cfg.Read().Quality.FormerProfiles)
	}
	// Its numbers cannot be read: a save that takes a name away waits, any other goes on.
	f.exec(`ALTER TABLE keep_titles RENAME TO away`)
	if e := f.save(false, 503, "", "4K", "HD"); keptCode(e) != "profile_use_unknown" {
		t.Error(e)
	}
	f.save(false, 200, `,"defaultAway":"4K"`, "Full HD", "4K", "HD")
	f.exec(`ALTER TABLE away RENAME TO keep_titles`)
}

// The settings changed without the console: the names that are gone are told, once each,
// and the person's choice is an entry like any other.
func TestProfileNamesGone(t *testing.T) {
	f := namesFixture(t)
	f.svc.KnownProfile = func(name string) bool {
		_, ok := core.FindProfile(f.cfg.Read().Quality.Profiles, name)
		return ok
	}
	if err := f.cfg.Update(func(c *config.Config) error {
		c.Quality.Profiles, c.Quality.Default = c.Quality.Profiles[1:], "4K"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	uses := func(token string, want int) string {
		return fmt.Sprint(f.call(token, "GET", "/profiles", want)["profiles"])
	}
	if got, want := uses(f.read, 200), `[map[gone:false imports:0 name:4K shows:0 titles:1] map[gone:true imports:0 name:HD shows:0 titles:2]]`; got != want {
		t.Errorf("%s", got)
	}
	uses(f.viewer, 401)
	f.indexed()
	for _, path := range []string{"?attention=1", "?page=1"} {
		if got := f.call(f.read, "GET", path, 200); got["attentionProfiles"] != 1.0 {
			t.Errorf("%s: %v", path, got["attentionProfiles"])
		}
	}
	if got := f.call(f.manage, "POST", "/"+f.film.String()+"/search", 409); keptCode(got) != "profile_gone" {
		t.Error(got)
	}
	f.save(false, 200, `,"formerProfiles":[{"from":"HD","to":"Spare"}]`, "4K", "Spare")
	if got := f.call(f.read, "GET", "?attention=1", 200); f.has() != "Spare Spare 4K" || got["attentionProfiles"] != 0.0 {
		t.Error(f.has(), got["attentionProfiles"])
	}
}

// Entries that are stored are no word for anything new: neither those that a client sends
// back, nor one whose profile came back without a save.
func TestStoredProfileNamesAreNoWord(t *testing.T) {
	for _, whole := range []bool{false, true} {
		t.Run(fmt.Sprint("whole ", whole), func(t *testing.T) {
			f := namesFixture(t)
			f.save(whole, 200, `,"formerProfiles":[{"from":"HD","to":"Spare"}]`, "4K", "Spare")
			e := f.save(whole, 409, `,"formerProfiles":[{"from":"HD","to":"Spare"}]`, "4K")
			if keptCode(e) != "profile_in_use" || f.has() != "Spare Spare 4K" {
				t.Fatal(e, f.has())
			}
			// By hand, or by settings that were restored.
			if err := f.cfg.Update(func(c *config.Config) error {
				p := c.Quality.Profiles[0]
				p.Name = "HD"
				c.Quality.Profiles = append(c.Quality.Profiles, p)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			f.exec(`UPDATE keep_titles SET profile='HD' WHERE profile='Spare'`)
			// One that says nothing gets the stored entries filled in, and has to be asked.
			if e := f.save(whole, 409, "", "4K", "Spare"); keptCode(e) != "profile_in_use" {
				t.Error(e)
			}
			f.save(whole, 200, `,"formerProfiles":[{"from":"HD","to":"Spare"}]`, "4K", "Spare")
			if f.has() != "Spare Spare 4K" {
				t.Error(f.has())
			}
			// An emptied name is refused at its field.
			if got := fmt.Sprint(f.save(whole, 400, "", "4K", "")); !strings.Contains(got, "quality.profiles[1].name") || strings.Contains(got, "formerProfiles") {
				t.Error(got)
			}
		})
	}
}

// The counts are those of the settings that the save replaces: when these change
// between, it asks again, and a name that is still written does not come back.
func TestProfileCountsAreOfTheSettings(t *testing.T) {
	f := namesFixture(t)
	if store.DialectOf(f.db) == store.Postgres {
		t.Skip("its triggers are SQLite's")
	}
	quality := func(former []config.FormerProfile, names ...string) (c config.Config) {
		for _, n := range names {
			c.Quality.Profiles = append(c.Quality.Profiles, core.QualityProfile{Name: n})
		}
		c.Quality.FormerProfiles = former
		return c
	}
	renamed := []config.FormerProfile{{From: "HD", To: "Full HD", Renamed: true}}
	prevs := []config.Config{quality(nil, "Full HD", "4K"), quality(renamed, "Full HD", "4K"), quality(renamed, "Full HD", "4K")}
	tries := 0
	err := admin.ProfileNames{Store: f.st}.Save(func(c *admin.ProfileCounts) error {
		next := quality(nil, "4K")
		_, err := c.Settle(&next, prevs[tries])
		tries++
		return err
	})
	if tries != 3 || !strings.Contains(admin.ProfileRefusal(err), `"Full HD" (2 films and episodes)`) {
		t.Errorf("%d tries, %v", tries, err)
	}
	// Somebody writes the old name between the move and the save.
	tries = 0
	err = admin.ProfileNames{Store: f.st}.Save(func(c *admin.ProfileCounts) error {
		next := quality(nil, "Full HD", "4K", "HD")
		_, err := c.Settle(&next, quality(renamed, "Full HD", "4K"))
		if tries++; tries == 1 {
			f.exec(`CREATE TRIGGER late AFTER UPDATE OF profile ON keep_titles BEGIN UPDATE keep_titles SET profile='HD' WHERE id=NEW.id; END`)
			f.exec(`UPDATE keep_titles SET profile='HD' WHERE profile='Full HD'`)
		}
		return err
	})
	if err == nil || !strings.Contains(admin.ProfileRefusal(err), "Try again shortly") {
		t.Error("it came back beside titles that have it:", err)
	}
}
