package keep

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// pressed is a Service on the show's world, with the profiles tv, home and HD.
func (w *showWorld) pressed() Service {
	w.t.Helper()
	must(w.db.ExecContext(w.t.Context(), `CREATE TABLE IF NOT EXISTS catalog_titles(key BIGINT PRIMARY KEY, type TEXT NOT NULL DEFAULT 'episode', title TEXT NOT NULL DEFAULT '', year INTEGER NOT NULL DEFAULT 0,
 show_title TEXT NOT NULL DEFAULT '', season INTEGER NOT NULL DEFAULT 0, episode INTEGER NOT NULL DEFAULT 0, show_key BIGINT NOT NULL DEFAULT 0)`))
	for _, e := range w.list.Episodes {
		must(w.db.ExecContext(w.t.Context(), `INSERT INTO catalog_titles(key,show_key) VALUES(?,?) ON CONFLICT DO NOTHING`, e.Key, w.list.Show))
	}
	nameTables(w.t, w.db)
	svc := wishes(w.s)
	svc.Episodes = w.episodes
	svc.KnownProfile = func(name string) bool { return slices.Contains([]string{"tv", "home", "HD"}, name) }
	return svc
}

// now is a press for the show as it is just now.
func (w *showWorld) now(wish Policy) *ShowPress {
	return &ShowPress{KeepID: w.show.ID, Revision: w.read().revision, Wish: &wish}
}

// copies are the episodes kept by anybody that have or had a copy, in key order.
func (w *showWorld) copies() (out []string) {
	w.t.Helper()
	check(w.t, w.s.each(w.t.Context(), `SELECT b.title_key FROM keep_bindings b WHERE `+everHeldSQL+` ORDER BY b.title_key`, func(rows *sql.Rows) error {
		var key core.RatingKey
		err := rows.Scan(&key)
		out = append(out, fmt.Sprintf("s%de%d", key.Season(), key.Episode()))
		return err
	}))
	return out
}

// A press that would let go of copies says how many and does nothing. Agreed to,
// it lets go of just these, in the next pass, whatever the way there. The preview
// says the same before.
func TestPressLetsGoOfWhatItSaid(t *testing.T) {
	other := actor(2, "sources.manage")
	one, all := Policy{Seasons: []int{1}}, Policy{All: true}
	for _, tc := range []struct {
		name   string
		before func(*testing.T, *showWorld, Service)
		wish   Policy
		goes   string // the held episodes that go
		kept   string // the numbers these are still kept under, if it is others
	}{
		{"seasons taken out", nil, one, "s2e1 s2e2 s3e1", ""},
		{"nothing taken out", nil, Policy{Seasons: []int{1, 2, 3}, Future: true}, "", ""},
		{"all that is not new", nil, Policy{Future: true}, "s1e1 s2e1 s2e2 s3e1", ""},
		{"another one wants them", func(t *testing.T, w *showWorld, svc Service) {
			must(svc.PressShow(t.Context(), other, w.show.TitleKey, w.now(Policy{Seasons: []int{2}})))
		}, one, "s3e1", ""},
		{"somebody keeps one by itself", func(t *testing.T, w *showWorld, svc Service) {
			must(w.s.Add(t.Context(), Keep{TitleKey: sxe(3, 1), Profile: "HD"}, other.reason()))
		}, one, "s2e1 s2e2", ""},
		{"one is switched on", func(t *testing.T, w *showWorld, svc Service) {
			must(svc.ChooseEpisode(t.Context(), other, w.show.TitleKey, sxe(3, 1), "", true))
		}, one, "s2e1 s2e2", ""},
		{"one lost its copy and is to have it back", func(t *testing.T, w *showWorld, svc Service) {
			w.exec(`UPDATE keep_bindings SET hold_id=NULL,ever_held=1 WHERE title_key=?`, sxe(3, 1))
		}, one, "s2e1 s2e2 s3e1", ""},
		// The two of season 2 have each other's number since, and no pass or follower
		// has been there: s2e1 is the one that was s2e2.
		{"they have other numbers, and one is switched on", func(t *testing.T, w *showWorld, svc Service) {
			must(svc.ChooseEpisode(t.Context(), other, w.show.TitleKey, sxe(2, 1), "", true))
			w.exec(`UPDATE keep_bindings SET hold_id=NULL,ever_held=0 WHERE title_key=?`, sxe(2, 2))
			w.number(2, 2002, 2001)
			w.number(3, 3009, 3001)
		}, one, "s3e2", "s3e1"},
		{"an earlier change is still to be seen to", func(t *testing.T, w *showWorld, svc Service) {
			in := w.now(Policy{Seasons: []int{1, 2}})
			var goes *LetGo
			if _, err := svc.PressShow(t.Context(), keeper, w.show.TitleKey, in); !errors.As(err, &goes) || goes.Episodes != 1 {
				t.Fatal(err)
			}
			in.Set = goes.Set
			must(svc.PressShow(t.Context(), keeper, w.show.TitleKey, in))
		}, one, "s2e1 s2e2 s3e1", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newShowWorld(t, all, 1, 2, 1)
			svc, ctx := w.pressed(), t.Context()
			w.pass(20)
			w.hold(sxe(1, 1), sxe(2, 1), sxe(2, 2), sxe(3, 1))
			if tc.before != nil {
				tc.before(t, w, svc)
			}
			want := strings.Fields(tc.goes)
			said := must(svc.Preview(ctx, keeper, w.show.TitleKey, &tc.wish, nil, 1, 100))
			var marked []string
			for _, e := range said.Episodes {
				if e.Goes {
					marked = append(marked, fmt.Sprintf("s%de%d", e.Season, e.Episode))
				}
			}
			if said.LetGo == nil || said.LetGo.Episodes != len(want) || (said.LetGo.Set == "") != (len(want) == 0) || !slices.Equal(marked, want) {
				t.Fatalf("the preview: %+v, marked %v", said.LetGo, marked)
			}
			if in := w.now(tc.wish); said.KeepID != in.KeepID || said.Revision != in.Revision {
				t.Errorf("the preview is of %d at %d", said.KeepID, said.Revision)
			}
			held, before := w.copies(), w.all()
			in := w.now(tc.wish)
			_, err := svc.PressShow(ctx, keeper, w.show.TitleKey, in)
			if len(want) > 0 {
				var goes *LetGo
				if !errors.As(err, &goes) || goes.Set != said.LetGo.Set || goes.Episodes != len(want) {
					t.Fatalf("not agreed: %v", err)
				}
				if w.all() != before {
					t.Fatal("something was written")
				}
				in.Set = goes.Set
				_, err = svc.PressShow(ctx, keeper, w.show.TitleKey, in)
			}
			check(t, err)
			w.pass(20)
			under := strings.Fields(cmp.Or(tc.kept, tc.goes))
			stay := slices.DeleteFunc(held, func(name string) bool { return slices.Contains(under, name) })
			if got := w.copies(); !slices.Equal(got, stay) {
				t.Errorf("%v stay, want %v", got, stay)
			}
		})
	}
}

// What was agreed to is a set, not a number: another episode in the place of one
// is another set, though the show itself did not change.
func TestPressAgreedToAnother(t *testing.T) {
	w := newShowWorld(t, Policy{All: true}, 1, 2)
	svc, ctx := w.pressed(), t.Context()
	w.pass(20)
	w.hold(sxe(1, 1), sxe(2, 1))
	in := w.now(Policy{Seasons: []int{1}})
	var goes *LetGo
	if _, err := svc.PressShow(ctx, keeper, w.show.TitleKey, in); !errors.As(err, &goes) || goes.Episodes != 1 {
		t.Fatal(err)
	}
	first := goes.Set
	must(w.s.Add(ctx, Keep{TitleKey: sxe(2, 1), Profile: "HD"}, owner)) // that one stays now
	w.hold(sxe(2, 2))
	in.Set = first
	if in.Revision != w.read().revision {
		t.Fatal("the show changed")
	}
	if _, err := svc.PressShow(ctx, keeper, w.show.TitleKey, in); !errors.As(err, &goes) || goes.Episodes != 1 || goes.Set == first {
		t.Fatalf("%v", err)
	}
	in.Set = goes.Set
	must(svc.PressShow(ctx, keeper, w.show.TitleKey, in))
}

// Who asks for a show that nobody keeps, and finds that somebody does by then, has
// not seen it: nothing of theirs is added to it.
func TestPressMeetsAnother(t *testing.T) {
	w := newShowWorld(t, Policy{Seasons: []int{1}}, 1, 1)
	before := w.all()
	err := w.s.tx(t.Context(), func(tx *sql.Tx) error {
		k := w.show
		k.Profile = "tv"
		_, err := w.s.WithTx(tx).keepShowAs(t.Context(), k, ShowPolicy{Policy: Policy{Seasons: []int{2}}}, actor(2, "sources.manage").reason(), nil, true)
		return err
	})
	if !errors.Is(err, ErrStale) || w.all() != before {
		t.Errorf("%v, and %s", err, w.all())
	}
}

// Whoever says what they want of a show that is kept has to have seen it as it is.
func TestPressOfAnotherShow(t *testing.T) {
	w := newShowWorld(t, Policy{Seasons: []int{1}, Specials: true}, 1, 1)
	svc, ctx, key := w.pressed(), t.Context(), w.show.TitleKey
	w.pass(20)
	refused := func(name string, in *ShowPress, want error) {
		t.Helper()
		if _, err := svc.PressShow(ctx, keeper, key, in); !errors.Is(err, want) {
			t.Errorf("%s: %v, want %v", name, err, want)
		}
	}
	all := Policy{All: true}
	refused("as if nobody kept it", &ShowPress{Wish: &all}, ErrStale)
	refused("another revision", &ShowPress{KeepID: w.show.ID, Revision: w.read().revision + 1, Wish: &all}, ErrStale)
	refused("another keep", &ShowPress{KeepID: w.show.ID + 1, Revision: w.read().revision, Wish: &all}, ErrStale)
	hd, none, sd := "HD", "", "SD"
	refused("an unknown profile", &ShowPress{KeepID: w.show.ID, Revision: w.read().revision, Profile: &sd}, ErrNoProfile)
	refused("no profile", &ShowPress{KeepID: w.show.ID, Revision: w.read().revision, Profile: &none}, ErrNoProfile)
	// A plain press needs none of that: it adds to what they want, and takes nothing.
	k := must(svc.PressShow(ctx, keeper, key, nil))
	if k.Wish == nil || !k.Wish.All || !k.Wish.Specials || k.Policy.narrows(*k.Wish) || k.Revision != w.read().revision {
		t.Errorf("a plain press: %+v", k)
	}
	// The profile alone leaves the wish as it is.
	k = must(svc.PressShow(ctx, keeper, key, &ShowPress{KeepID: k.ID, Revision: k.Revision, Profile: &hd}))
	if k.Profile != "HD" || !k.Wish.Specials {
		t.Errorf("a profile: %+v", k)
	}
	// Also for somebody without a part in it, who gets none by that.
	tv := "tv"
	k = must(svc.PressShow(ctx, actor(2, "sources.manage"), key, &ShowPress{KeepID: k.ID, Revision: k.Revision, Profile: &tv}))
	if k.Profile != "tv" || k.Wish != nil || len(k.By) != 1 {
		t.Errorf("a profile by another one: %+v", k)
	}
	// By a press for neither they want the whole show.
	if k = must(svc.PressShow(ctx, actor(2, "sources.manage"), key, &ShowPress{KeepID: k.ID, Revision: k.Revision})); k.Wish == nil || !k.Wish.All || k.Wish.Specials || !k.Policy.Specials {
		t.Errorf("another one: %+v", k)
	}
	seen := ShowPress{KeepID: k.ID, Revision: k.Revision, Wish: &all}
	for _, p := range []Principal{keeper, actor(2, "sources.manage")} {
		must(svc.UnkeepShow(ctx, p, key))
	}
	refused("over since", &seen, ErrStale)
	w.pass(20)
	refused("gone since", &seen, ErrStale)
	if again := must(svc.PressShow(ctx, keeper, key, &ShowPress{Wish: &Policy{Seasons: []int{2}}, Profile: &hd})); again.ID == k.ID || again.Profile != "HD" || again.Policy.All {
		t.Errorf("kept anew: %+v", again)
	}
	if _, err := svc.PressShow(ctx, actor(3, "sources.view"), key, nil); !errors.Is(err, ErrForbidden) {
		t.Error(err)
	}
}

// Without today's episodes nobody can say what goes: nothing is taken away then.
func TestPressWithoutEpisodes(t *testing.T) {
	w := newShowWorld(t, Policy{Seasons: []int{1, 2}}, 1, 1)
	svc, ctx, key := w.pressed(), t.Context(), w.show.TitleKey
	w.pass(20)
	w.list = core.EpisodeList{Show: key}
	if _, err := svc.PressShow(ctx, keeper, key, w.now(Policy{Seasons: []int{1}})); !errors.Is(err, ErrNotLoaded) {
		t.Errorf("less: %v", err)
	}
	must(svc.PressShow(ctx, keeper, key, w.now(Policy{Seasons: []int{1, 2, 3}})))
	// So is what an end of the show, before it was kept anew, left to the next pass.
	must(svc.UnkeepShow(ctx, keeper, key))
	must(svc.PressShow(ctx, keeper, key, &ShowPress{Wish: &Policy{Seasons: []int{1}}}))
	if v := must(svc.Preview(ctx, keeper, key, &Policy{All: true}, nil, 1, 10)); v.LetGo != nil {
		t.Errorf("kept anew: %+v", v.LetGo)
	}
	svc.Episodes = func(context.Context, core.RatingKey) (core.EpisodeList, error) {
		return core.EpisodeList{}, core.ErrNotFound
	}
	if _, err := svc.PressShow(ctx, keeper, core.ShowKey(78), nil); !errors.Is(err, ErrNotCatalogued) {
		t.Errorf("a show nobody knows: %v", err)
	}
}

// What an earlier change lets go of was agreed to then: while the episodes are not
// known, only a change that takes something away itself is refused.
func TestPressWithoutEpisodesAfterAnEarlierOne(t *testing.T) {
	hd, two := "HD", Policy{Seasons: []int{1, 2}}
	for _, tc := range []struct {
		name string
		p    Principal
		in   ShowPress
		want error
	}{
		{"more", keeper, ShowPress{Wish: &Policy{Seasons: []int{1, 2, 4}}}, nil},
		{"what is wanted already", keeper, ShowPress{Wish: &two}, nil},
		{"a profile", keeper, ShowPress{Profile: &hd}, nil},
		{"another one's wish", actor(2, "sources.manage"), ShowPress{Wish: &Policy{Seasons: []int{2}}}, nil},
		{"less", keeper, ShowPress{Wish: &Policy{Seasons: []int{1}}}, ErrNotLoaded},
		{"less and more", keeper, ShowPress{Wish: &Policy{Seasons: []int{1, 3}}}, ErrNotLoaded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newShowWorld(t, Policy{All: true}, 1, 1, 1)
			svc, ctx, key := w.pressed(), t.Context(), w.show.TitleKey
			w.pass(20)
			w.hold(sxe(1, 1), sxe(2, 1), sxe(3, 1))
			in, goes := w.now(two), (*LetGo)(nil)
			if _, err := svc.PressShow(ctx, keeper, key, in); !errors.As(err, &goes) {
				t.Fatal(err)
			}
			in.Set = goes.Set
			must(svc.PressShow(ctx, keeper, key, in))
			list := w.list
			w.list = core.EpisodeList{Show: key}
			tc.in.KeepID, tc.in.Revision = w.show.ID, w.read().revision
			if _, err := svc.PressShow(ctx, tc.p, key, &tc.in); !errors.Is(err, tc.want) {
				t.Fatalf("%v, want %v", err, tc.want)
			}
			if v := must(svc.Preview(ctx, keeper, key, &two, nil, 1, 10)); v.LetGo != nil {
				t.Errorf("the preview knows what goes: %+v", v.LetGo)
			}
			w.list = list
			w.pass(20)
			if got := strings.Join(w.copies(), " "); got != "s1e1 s2e1" {
				t.Errorf("%s stay", got)
			}
		})
	}
}

// A preview without a policy is that of a stop: what the others want, and what goes.
func TestPreviewWithoutMe(t *testing.T) {
	w := newShowWorld(t, Policy{All: true}, 1, 1)
	svc, ctx, key := w.pressed(), t.Context(), w.show.TitleKey
	w.pass(20)
	w.hold(sxe(1, 1), sxe(2, 1))
	if v := must(svc.Preview(ctx, keeper, key, nil, nil, 1, 100)); v.LetGo == nil || v.LetGo.Episodes != 2 || v.Included != 0 {
		t.Errorf("alone: %+v", v)
	}
	must(svc.PressShow(ctx, actor(2, "sources.manage"), key, w.now(Policy{Seasons: []int{2}})))
	if v := must(svc.Preview(ctx, keeper, key, nil, nil, 1, 100)); v.LetGo == nil || v.LetGo.Episodes != 1 || v.Included != 1 || !v.Episodes[0].Goes || v.Policy.All {
		t.Errorf("beside another one: %+v", v)
	}
	must(svc.UnkeepShow(ctx, keeper, key))
	w.pass(20)
	w.wants("after the stop", "s2e1")
}

// The preview of a kept show knows what was said of single episodes, who each one
// is, and the copies of episodes that the catalogue does not list any more.
func TestPreviewOfKeptShow(t *testing.T) {
	w := newShowWorld(t, Policy{Seasons: []int{1}}, 3, 1)
	svc, ctx, key := w.pressed(), t.Context(), w.show.TitleKey
	w.pass(20)
	w.hold(sxe(1, 2))
	w.choose(sxe(1, 1), choiceOff)
	w.choose(sxe(2, 1), choiceOn)
	w.list.Episodes = slices.Delete(w.list.Episodes, 1, 2)
	w.list.Seasons[0].Count = 2
	v := must(svc.Preview(ctx, keeper, key, &Policy{Seasons: []int{1}}, nil, 1, 100))
	var got []string
	for _, e := range v.Episodes {
		got = append(got, fmt.Sprintf("s%de%d %s %s %s", e.Season, e.Episode, e.ID, e.State, e.By))
	}
	want := "s1e1 tmdb:1001 left-out choice, s1e3 tmdb:1003 included season, s1e2 tmdb:1002 left-out not-listed, s2e1 tmdb:2001 included choice"
	if strings.Join(got, ", ") != want {
		t.Errorf("%s\nwant %s", strings.Join(got, ", "), want)
	}
	if by := must(svc.ChooseEpisode(ctx, keeper, key, sxe(1, 2), "tmdb:1002", false)); by {
		t.Error("nobody keeps it by itself")
	}
	must(w.s.Add(ctx, Keep{TitleKey: sxe(1, 3), Profile: "HD"}, owner))
	if by := must(svc.ChooseEpisode(ctx, keeper, key, sxe(1, 3), "", false)); !by {
		t.Error("somebody keeps it by itself")
	}
}

// The show, its preview and the switch of an episode say the same of what is held and
// kept: by who the episode is, on the accounts in use.
func TestShowAndPreviewAgree(t *testing.T) {
	w := newShowWorld(t, Policy{Seasons: []int{1}}, 3, 2)
	svc, ctx, key, other := w.pressed(), t.Context(), w.show.TitleKey, actor(2, "sources.manage")
	svc.Configured = func() map[string]string { return map[string]string{"p": "cred"} }
	check(t, w.s.RememberAccount(ctx, "p", "cred", "a", func() bool { return true }))
	w.pass(20)
	w.hold(sxe(1, 1), sxe(1, 2))
	for i, status := range []RouteStatus{RoutePresent, RoutePending} {
		b := must(w.s.Bindings(ctx, w.find(sxe(1, i+1)).ID))[0]
		check(t, w.s.PutRoute(ctx, Route{HoldID: b.HoldID, ProviderID: "p", AccountFP: "a", ItemID: "i", Origin: OriginMatched, Status: status, Selection: Selection{All: true}, SeenAt: testEpoch}))
	}
	must(w.s.Add(ctx, Keep{TitleKey: sxe(2, 1), Profile: "HD"}, other.reason()))
	must(w.s.Add(ctx, Keep{TitleKey: sxe(1, 1), Profile: "HD"}, other.reason()))
	w.exec(`UPDATE keep_bindings SET story='tmdb:2001' WHERE title_key=?`, sxe(2, 1))
	agree := func(name string, kept string) {
		t.Helper()
		show, wish := must(svc.Show(ctx, keeper, key, Evidence{Configured: svc.Configured()})), Policy{Seasons: []int{1}}
		v := must(svc.Preview(ctx, keeper, key, &wish, nil, 1, 100))
		if show.Preview.PreviewCounts != v.PreviewCounts || len(show.Preview.Seasons) != len(v.Seasons) {
			t.Errorf("%s: the show %+v, the preview %+v", name, show.Preview.PreviewCounts, v.PreviewCounts)
		}
		for i, s := range v.Seasons {
			of := show.Preview.Seasons[i]
			if s.PreviewCounts != of.PreviewCounts || (s.Progress == nil) != (of.Progress == nil) || s.Progress != nil && *s.Progress != *of.Progress {
				t.Errorf("%s, season %d: the show %+v %+v, the preview %+v %+v", name, s.Season, of.PreviewCounts, of.Progress, s.PreviewCounts, s.Progress)
			}
		}
		if p := v.Seasons[0].Progress; p.Held != 1 || p.Wanted != 3 {
			t.Errorf("%s: %+v", name, p)
		}
		var got []string
		for _, e := range v.Episodes {
			if e.Kept != nil {
				got = append(got, e.ID[len("tmdb:"):])
			}
		}
		if strings.Join(got, " ") != kept {
			t.Errorf("%s: kept are %v, want %s", name, got, kept)
		}
	}
	agree("as they were", "1001 1002 1003 2001")
	// The first two have each other's number, and so do those of season 2.
	w.number(1, 1002, 1001, 1003)
	w.number(2, 2002, 2001)
	agree("renumbered", "1002 1001 1003 2001")
	w.pass(20)
	agree("after a pass", "1002 1001 1003 2001")
	for _, tc := range []struct {
		at      core.RatingKey
		id      string
		besides bool
	}{{sxe(1, 1), "tmdb:1002", false}, {sxe(1, 2), "tmdb:1001", true}, {sxe(2, 1), "tmdb:2002", false}, {sxe(2, 2), "tmdb:2001", true}} {
		if by := must(svc.ChooseEpisode(ctx, keeper, key, tc.at, tc.id, false)); by != tc.besides {
			t.Errorf("%s: somebody keeps it besides: %t", tc.id, by)
		}
	}
}

// A show that only lists keep is theirs until a person says what they want of it:
// then that counts, and what they leave out goes if they agree. A press that says
// nothing takes nothing away. When the last person stops, the lists count again.
func TestPressOfAListsShow(t *testing.T) {
	ctx, list, two := t.Context(), Reason{ReasonList, "7"}, actor(2, "sources.manage")
	for _, tc := range []struct {
		name  string
		press *ShowPress // its keep and revision are filled in; nil for a plain press
		want  Policy
		goes  int
	}{
		{"plain", nil, Policy{All: true, Future: true, Specials: true}, 0},
		{"with a body that says nothing", &ShowPress{}, Policy{All: true, Future: true, Specials: true}, 0},
		{"less", &ShowPress{Wish: &Policy{Seasons: []int{1}}}, Policy{Seasons: []int{1}}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newShowWorld(t, Policy{Seasons: []int{1}}, 1, 1)
			svc, key, lists := w.pressed(), w.show.TitleKey, Policy{All: true, Specials: true}
			must(w.s.keepShow(ctx, w.show, ShowPolicy{Policy: lists, Auto: true}, list, nil))
			must(svc.UnkeepShow(ctx, keeper, key))
			w.pass(20)
			w.hold(sxe(1, 1), sxe(2, 1))
			in := tc.press
			if in != nil {
				in.KeepID, in.Revision = w.show.ID, w.read().revision
			}
			_, err := svc.PressShow(ctx, two, key, in)
			var goes *LetGo
			if tc.goes > 0 {
				if !errors.As(err, &goes) || goes.Episodes != tc.goes {
					t.Fatalf("not agreed: %v", err)
				}
				in.Set = goes.Set
				_, err = svc.PressShow(ctx, two, key, in)
			}
			check(t, err)
			w.pass(20)
			if sh := w.read(); sh.policy.All != tc.want.All || sh.policy.Specials != tc.want.Specials || sh.policy.Future != tc.want.Future || len(w.copies()) != 2-tc.goes {
				t.Errorf("%+v, %v stay", sh.policy, w.copies())
			}
			if v := must(svc.Preview(ctx, two, key, nil, nil, 1, 10)); v.LetGo == nil || v.LetGo.Episodes != 0 || !v.Policy.All || v.Policy.Future {
				t.Errorf("the preview of a stop: %+v", v)
			}
			if still := must(svc.UnkeepShow(ctx, two, key)); !still || !w.read().policy.All || w.read().policy.Future {
				t.Errorf("after the stop: still %t, %+v", still, w.read().policy)
			}
		})
	}
}

// A stop of the last person beside a list that wants the show no more takes nothing
// away: what is held stays with that list.
func TestStopBesideALeftList(t *testing.T) {
	w := newShowWorld(t, Policy{All: true}, 2)
	svc, ctx, key := w.pressed(), t.Context(), w.show.TitleKey
	must(w.s.keepShow(ctx, w.show, ShowPolicy{Policy: Policy{All: true}}, Reason{ReasonList, "7"}, nil))
	w.pass(20)
	w.hold(sxe(1, 1))
	w.exec(`UPDATE keep_reasons SET reason='left' WHERE keep_id=? AND reason='list'`, w.show.ID)
	if v := must(svc.Preview(ctx, keeper, key, nil, nil, 1, 10)); v.LetGo == nil || v.LetGo.Episodes != 0 || v.Included != 0 || v.Kept == 0 {
		t.Errorf("the preview: %+v", v)
	}
	if still := must(svc.UnkeepShow(ctx, keeper, key)); !still || !w.read().left {
		t.Errorf("still kept: %t", still)
	}
	w.pass(20)
	w.wants("after the stop", "s1e1")
	less := Policy{Seasons: []int{2}}
	if k := must(svc.PressShow(ctx, keeper, key, w.now(less))); k.Policy.All || k.Wish == nil {
		t.Errorf("kept again: %+v", k)
	}
	w.pass(20)
	w.wants("nothing that is held ends by that", "s1e1")
}

// While the episodes of a show that only lists keep are not known, a person's wish for
// less is refused: it would count instead of theirs. One that its lists have left
// wants nothing, so no wish takes anything away.
func TestPressOfAListsShowWithoutEpisodes(t *testing.T) {
	ctx, less := t.Context(), Policy{Seasons: []int{1}}
	for _, tc := range []struct {
		name string
		wish *Policy
		left bool
		want error
	}{
		{"nothing said", nil, false, nil},
		{"less", &less, false, ErrNotLoaded},
		{"less, when the lists have left it", &less, true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newShowWorld(t, Policy{All: true}, 1, 1)
			svc, key := w.pressed(), w.show.TitleKey
			w.pass(20)
			w.hold(sxe(2, 1))
			must(svc.UnkeepShow(ctx, keeper, key)) // no pass sees to this end before it is kept again
			must(w.s.keepShow(ctx, w.show, ShowPolicy{Policy: Policy{All: true}}, Reason{ReasonList, "7"}, nil))
			if tc.left {
				w.exec(`UPDATE keep_reasons SET reason='left' WHERE keep_id=? AND reason='list'`, w.show.ID)
			}
			w.list = core.EpisodeList{Show: key}
			if _, err := svc.PressShow(ctx, keeper, key, &ShowPress{KeepID: w.show.ID, Revision: w.read().revision, Wish: tc.wish}); !errors.Is(err, tc.want) {
				t.Errorf("%v, want %v", err, tc.want)
			}
		})
	}
}

// What is said of a kept show: everybody's wishes, and how far each season is.
func TestShowOfAll(t *testing.T) {
	w := newShowWorld(t, Policy{Seasons: []int{1}}, 2, 1)
	svc, ctx, key := w.pressed(), t.Context(), w.show.TitleKey
	other := actor(2, "sources.manage")
	w.pass(20)
	must(svc.PressShow(ctx, other, key, w.now(Policy{Seasons: []int{2}, Future: true})))
	w.pass(20)
	k := must(svc.Show(ctx, other, key, Evidence{Configured: map[string]string{}}))
	if k.Wish == nil || !k.Wish.Since.Equal(w.clock.db) || !slices.Equal(k.Policy.Seasons, []int{1, 2}) || len(k.By) != 2 || k.By[0].Person > k.By[1].Person ||
		len(k.Preview.Seasons) != 2 || k.Preview.Seasons[0].Progress == nil || k.Preview.Seasons[0].Progress.Wanted != 2 || !k.Preview.Complete || k.Sum.Wanted != 3 {
		t.Errorf("%+v", k)
	}
	if k = must(svc.Show(ctx, actor(9, "sources.view"), key, Evidence{Configured: map[string]string{}})); k.Wish != nil {
		t.Errorf("somebody else's: %+v", k)
	}
	w.stop()
	if _, err := svc.Show(ctx, other, key, Evidence{}); !errors.Is(err, ErrNotFound) {
		t.Errorf("nobody keeps it: %v", err)
	}
}
