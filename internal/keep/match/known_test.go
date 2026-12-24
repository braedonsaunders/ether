package match

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/vault"
)

// arrWorld is an install with nothing kept, one account and what a Sonarr or Radarr says
// it has. Whatever searches or adds fails the test.
type arrWorld struct {
	*testing.T
	Sources
	accounts []debrid.KeepInventory
	files    map[string][]debrid.KeepFile // of a torrent, wherever it is
	reads    map[string]int               // of the files of an item
	names    []debrid.KeepNames
	episodes core.EpisodeList
	loads    [][]int
	came     map[int]keep.ImportCopy
	shows    map[int][]keep.ImportEpisode
	barred   map[string]bool
	service  keep.Service
	turn     *keep.Imports
	lists    func() error // before the catalogue says a show's episodes
	ask      func() error // before every answer the turn gets from outside its database
}

const arrOne = "one"

var (
	arrOwner = keep.Principal{ID: 1, Owner: true}
	film     = core.MovieKey(70)
	arrShow  = core.ShowKey(5)
	errDown  = errors.New("the account does not answer")
)

func hashOf(c string) string { return strings.Repeat(c, 40) }

func sized(path string, size int64) debrid.KeepFile {
	return debrid.KeepFile{Path: path, Size: size, Selected: true}
}

func newArrWorld(t *testing.T) *arrWorld {
	core.ForgetPrivateHashes()
	t.Cleanup(core.ForgetPrivateHashes)
	s, _ := fixture(t)
	s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return executionTime, nil })
	must(dbOf(s.Store).ExecContext(t.Context(), `DELETE FROM keep_titles`))
	w := &arrWorld{T: t, Sources: s, files: map[string][]debrid.KeepFile{}, reads: map[string]int{}, came: map[int]keep.ImportCopy{}, shows: map[int][]keep.ImportEpisode{}, barred: map[string]bool{}, ask: func() error { return nil }, lists: func() error { return nil },
		names: []debrid.KeepNames{{ProviderID: arrOne, Hashes: map[string][]string{}, Listed: map[string]string{}}}}
	w.account(arrOne, config.DebridRealDebrid)
	w.InstallID = "local"
	w.Claim = func(context.Context, string, string, string, string, string) (debrid.KeepClaim, bool, error) {
		return debrid.KeepClaim{}, false, nil
	}
	w.Add = func(context.Context, string, debrid.KeepAdd) (debrid.KeepReceipt, error) {
		t.Error("an add")
		return debrid.KeepReceipt{}, errors.New("no")
	}
	w.Search = func(context.Context, *core.Title, string) ([]core.Release, error) {
		t.Error("a search")
		return nil, nil
	}
	w.Inventories = func(context.Context) []debrid.KeepInventory { return slices.Clone(w.accounts) }
	w.Title = func(_ context.Context, key core.RatingKey) (*core.Title, error) {
		if key.Kind() == core.KindMovie {
			return &core.Title{Key: key, Type: core.TypeMovie, Title: "A Film", Year: 2020, Released: executionTime.AddDate(-5, 0, 0)}, nil
		}
		for _, e := range w.episodes.Episodes {
			if e.Key == key {
				return &core.Title{Key: key, Type: core.TypeEpisode, ShowKey: arrShow, ShowTitle: "Signal", Season: e.Season, Episode: e.Episode, IDs: e.IDs, Released: e.AirDate}, nil
			}
		}
		return nil, core.ErrNotFound
	}
	w.service = keep.Service{Store: w.Store, ProfileFor: func(context.Context, int64, core.RatingKey) (string, error) { return "HD", nil }}
	w.term()
	return w
}

// account adds an account of a kind to the install.
func (w *arrWorld) account(id, kind string) *debrid.KeepInventory {
	w.accounts = append(w.accounts, debrid.KeepInventory{ProviderID: id, Kind: kind, Fingerprint: id + " user", CredentialFP: id + " cred", Items: map[string][]debrid.KeepItem{},
		Files: func(_ context.Context, hash, item string) ([]debrid.KeepFile, error) {
			w.reads[id+" "+item]++
			return w.files[hash], nil
		},
		State: func(_ context.Context, hash, _ string) debrid.KeepLookup {
			return debrid.KeepLookup{Answer: debrid.KeepPresent, Hash: hash, State: debrid.ObservedFinished}
		}})
	return &w.accounts[len(w.accounts)-1]
}

// has puts a torrent on the first account, under a name.
func (w *arrWorld) has(hash, name string, files ...debrid.KeepFile) {
	w.accounts[0].Items[hash] = []debrid.KeepItem{{ID: "item " + hash[:4], State: debrid.ObservedFinished}}
	w.files[hash] = files
	key := debrid.KeepNameKey(name)
	w.names[0].Hashes[key], w.names[0].Listed[hash] = append(w.names[0].Hashes[key], hash), name
}

// term is a new term of the leader: nothing but the database is left of the one before.
func (w *arrWorld) term() {
	find := &Finder{Sources: w.Sources, Names: func(context.Context) []debrid.KeepNames { return w.names }, Known: func(_ context.Context, t *core.Title, r core.Release) (core.Release, bool) {
		if w.barred[r.InfoHash] {
			return core.Release{}, false
		}
		if r.Target = nil; t.Type == core.TypeEpisode && r.InfoHash != hashOf("c") {
			r.Target = &core.ReleaseTarget{Season: t.Season, Episode: t.Episode}
		}
		return r, true
	}}
	w.turn = &keep.Imports{Store: w.Store, Find: func(ctx context.Context, wants []keep.ImportWant) (keep.ImportFound, error) {
		if err := w.ask(); err != nil {
			return nil, err
		}
		return find.Find(ctx, wants)
	}, Forget: find.Forget, Prepare: find.Prepare, Profile: w.service.ProfileFor,
		Resolve: func(_ context.Context, show bool, ids core.IDs) (core.RatingKey, error) {
			if err := w.ask(); err != nil {
				return 0, err
			}
			switch {
			case show && ids.TVDB == 5:
				return arrShow, nil
			case !show && ids.TMDB > 0:
				return core.MovieKey(ids.TMDB), nil
			}
			return 0, core.ErrNotFound
		},
		Read: func(_ context.Context, _ string, item int, t keep.ImportTitle) (keep.ImportTitle, error) {
			if t.Show {
				t.Episodes = w.shows[item]
				for _, e := range t.Episodes {
					if e.File != 0 && !slices.ContainsFunc(t.Copies, func(c keep.ImportCopy) bool { return c.File == e.File }) {
						t.Copies = append(t.Copies, keep.ImportCopy{File: e.File, Size: int64(e.File)})
					}
				}
			}
			return t, w.ask()
		},
		Came: func(_ context.Context, _ string, files map[int]bool) (map[int]keep.ImportCopy, error) {
			out := maps.Clone(w.came)
			maps.DeleteFunc(out, func(id int, _ keep.ImportCopy) bool { return !files[id] })
			return out, w.ask()
		},
		Episodes: func(context.Context, core.RatingKey) (core.EpisodeList, error) {
			return w.episodes, errors.Join(w.lists(), w.ask())
		},
		Load: func(_ context.Context, _ core.RatingKey, seasons []int) error {
			w.loads = append(w.loads, seasons)
			return nil
		}}
}

// next does pieces until there is nothing more to do now. What fails is put off, and shows
// in the summary.
func (w *arrWorld) next() {
	w.Helper()
	for range 200 {
		if did, _, err := w.turn.Next(w.Context()); !did {
			check(w.T, err)
			return
		}
	}
	w.Fatal("it does not end")
}

func (w *arrWorld) begin(source string, items ...keep.ImportItem) keep.ImportSummary {
	w.Helper()
	check(w.T, w.service.BeginImport(w.Context(), arrOwner, source, items))
	w.next()
	return must(w.service.Import(w.Context(), arrOwner, source))
}

func (w *arrWorld) confirm(source string, c keep.ImportConfirm) {
	w.Helper()
	check(w.T, w.service.ConfirmImport(w.Context(), arrOwner, source, c))
	w.next()
}

// left is how many titles of source are still to do.
func (w *arrWorld) left(source string) int {
	sum, err := w.service.Import(w.Context(), arrOwner, source)
	if errors.Is(err, keep.ErrNotFound) {
		return 0
	}
	check(w.T, err)
	return sum.Titles
}

// of is the hash a title is bound to, "" for none, "missing" with a job and "not kept"
// without a keep.
func (w *arrWorld) of(key core.RatingKey) string {
	w.Helper()
	k, err := w.Store.Find(w.Context(), key, keep.ScopeTitle, keep.AutoSlot)
	if errors.Is(err, keep.ErrNotFound) {
		return "not kept"
	}
	check(w.T, err)
	b := must(w.Store.Bindings(w.Context(), k.ID))[0]
	jobs := must(w.Store.Jobs(w.Context(), k.ID))
	switch {
	case b.HoldID != 0 && len(jobs) > 0:
		w.Errorf("%d is bound and has a job", key)
		fallthrough
	case b.HoldID != 0:
		return must(w.Store.Hold(w.Context(), b.HoldID)).ContentKey
	case len(jobs) > 0:
		return "missing"
	}
	return ""
}

func arrFilm(item int, tmdb int64, wanted bool, copies ...keep.ImportCopy) keep.ImportItem {
	return keep.ImportItem{Item: item, ArrProfile: 4, ImportTitle: keep.ImportTitle{Name: "A Film", Year: 2020, IDs: core.IDs{TMDB: tmdb}, Wanted: wanted, Copies: copies}}
}

// The three ways to a file, each with a torrent that has it, one with another size, two
// that have it, and none. The torrent's own files decide every time; nothing is searched
// and nothing added.
func TestImportFindsTheCopy(t *testing.T) {
	a, b := hashOf("a"), hashOf("b")
	const name, size = "A.Film.2020-GRP", int64(5 << 30)
	ways := map[string]keep.ImportCopy{
		"hash":        {Hash: a},
		"path":        {From: []string{"/downloads/films/" + name + "/sub/a.film.mkv"}},
		"single file": {From: []string{"/mnt/all/" + name + ".mkv"}},
		"windows":     {From: []string{`D:\downloads\` + name + `\a.film.mkv`}},
		"name":        {Name: name},
	}
	for way, c := range ways {
		for _, tc := range []struct {
			name  string
			setup func(w *arrWorld)
			want  string
		}{
			{"there", func(w *arrWorld) { w.has(a, name, sized("a.film.mkv", size)) }, a},
			{"there with other files", func(w *arrWorld) {
				w.has(a, name, sized("a.film.mkv", size), sized("a.film.sample.mkv", 1<<20), sized("a.film.nfo", 10))
			}, a},
			{"another size", func(w *arrWorld) { w.has(a, name, sized("a.film.mkv", size-1)) }, map[bool]string{true: a, false: "missing"}[way == "hash"]},
			{"not selected", func(w *arrWorld) { w.has(a, name, debrid.KeepFile{Path: "a.film.mkv", Size: size}) }, "missing"},
			{"two", func(w *arrWorld) {
				w.has(a, name, sized("a.film.mkv", size))
				w.has(b, name, sized("a.film.mkv", size))
			}, map[bool]string{true: a, false: "missing"}[way == "hash"]},
			{"two of one name, one with that size", func(w *arrWorld) {
				w.has(b, name, sized("a.film.mkv", size+1))
				w.has(a, name, sized("a.film.mkv", size))
			}, a},
			{"none", func(*arrWorld) {}, "missing"},
			{"failed there", func(w *arrWorld) {
				w.has(a, name, sized("a.film.mkv", size))
				w.accounts[0].Items[a] = nil
			}, "missing"},
			{"blocked", func(w *arrWorld) {
				w.has(a, name, sized("a.film.mkv", size))
				w.barred[a] = true
			}, "missing"},
		} {
			t.Run(way+"/"+tc.name, func(t *testing.T) {
				w := newArrWorld(t)
				tc.setup(w)
				w.came[3] = c
				sum := w.begin("radarr", arrFilm(7, 70, true, keep.ImportCopy{File: 3, Size: size}))
				if !sum.Ready || sum.Films != 1 || sum.Files != 1 || sum.Disk != 0 || w.of(film) != "not kept" {
					t.Fatalf("summary %+v, %s", sum, w.of(film))
				}
				w.confirm("radarr", keep.ImportConfirm{})
				if got := w.of(film); got != tc.want || w.left("radarr") != 0 {
					t.Errorf("got %s, %d left", got, w.left("radarr"))
				}
				if tc.want == a {
					var origin string
					check(t, dbOf(w.Store).QueryRowContext(t.Context(), `SELECT origin FROM keep_routes`).Scan(&origin))
					if origin != "matched" {
						t.Errorf("the item is %s", origin)
					}
				}
			})
		}
	}
}

// A hash that is not there does not end it: the same file can be there in another torrent.
func TestImportGoesOnToTheNextWay(t *testing.T) {
	w := newArrWorld(t)
	w.has(hashOf("b"), "A.Film.2020-GRP", sized("a.film.mkv", 9))
	w.came[3] = keep.ImportCopy{Hash: hashOf("a"), Name: "A.Film.2020-GRP"}
	w.begin("radarr", arrFilm(7, 70, true, keep.ImportCopy{File: 3, Size: 9}))
	w.confirm("radarr", keep.ImportConfirm{})
	if got := w.of(film); got != hashOf("b") {
		t.Error(got)
	}
}

// What an account that does not say what it has means for a title, for every kind that
// has a list.
func TestImportWaitsForAccounts(t *testing.T) {
	const name = "A.Film.2020-GRP"
	for _, kind := range []string{config.DebridRealDebrid, config.DebridAllDebrid, config.DebridTorBox, config.DebridDebridLink, config.DebridOffcloud, config.DebridTorrin} {
		for _, tc := range []struct {
			name  string
			setup func(w *arrWorld)
			want  string
			waits bool
		}{
			{"found", func(w *arrWorld) { w.has(hashOf("a"), name, sized("a.mkv", 9)) }, hashOf("a"), false},
			{"not on it", func(*arrWorld) {}, "missing", false},
			{"unreadable", func(w *arrWorld) { w.accounts[0].Err = errDown }, "not kept", true},
			{"nobody waits for it any more", func(w *arrWorld) {
				w.accounts[0].Err, w.accounts[0].Left = errDown, true
				w.account("two", config.DebridRealDebrid)
			}, "missing", false},
			{"in an unknown state", func(w *arrWorld) { w.accounts[0].Uncertain = map[string]bool{hashOf("a"): true} }, "not kept", true},
			{"unreadable, and another has it", func(w *arrWorld) {
				w.has(hashOf("a"), name, sized("a.mkv", 9))
				other := w.account("two", config.DebridRealDebrid)
				other.Err = errDown
			}, hashOf("a"), false},
			{"its names unreadable", func(w *arrWorld) { w.names[0].Err = errDown }, "not kept", true},
			{"its files unreadable", func(w *arrWorld) {
				w.has(hashOf("a"), name)
				w.accounts[0].Files = func(context.Context, string, string) ([]debrid.KeepFile, error) { return nil, errDown }
			}, "not kept", true},
			{"still downloading", func(w *arrWorld) {
				w.has(hashOf("a"), name, sized("a.mkv", 9))
				w.accounts[0].Items[hashOf("a")][0].State = debrid.ObservedTransfer
				w.accounts[0].State = func(context.Context, string, string) debrid.KeepLookup {
					return debrid.KeepLookup{Answer: debrid.KeepPresent, Hash: hashOf("a"), State: debrid.ObservedTransfer}
				}
			}, "missing", false},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				w := newArrWorld(t)
				w.accounts[0].Kind = kind
				w.came[3] = keep.ImportCopy{Hash: hashOf("a"), Name: name}
				w.begin("radarr", arrFilm(7, 70, true, keep.ImportCopy{File: 3, Size: 9}))
				tc.setup(w)
				w.confirm("radarr", keep.ImportConfirm{})
				sum, _ := w.service.Import(t.Context(), arrOwner, "radarr")
				// What the account says of one item is not the account.
				unread := tc.waits && !strings.HasPrefix(tc.name, "in an") && !strings.HasPrefix(tc.name, "its files")
				if got := w.of(film); got != tc.want || (sum.Waits == 1) != tc.waits || unread != slices.Equal(sum.WaitsFor, []string{arrOne}) {
					t.Errorf("got %s, waits %+v", got, sum)
				}
			})
		}
	}
}

// Who gets what, by whether it is wanted there and what is known of its file.
func TestImportWhatIsWanted(t *testing.T) {
	known := keep.ImportCopy{Hash: hashOf("a")}
	for _, tc := range []struct {
		name    string
		wanted  bool
		file    bool
		came    *keep.ImportCopy
		there   bool
		disk    bool
		want    string
		summary [4]int // films, files, disk, unwanted
	}{
		{"wanted, no file", true, false, nil, false, false, "missing", [4]int{1, 0, 0, 0}},
		{"wanted, there", true, true, &known, true, false, hashOf("a"), [4]int{1, 1, 0, 0}},
		{"wanted, by a client without torrents", true, true, &keep.ImportCopy{Other: true}, false, false, "missing", [4]int{1, 1, 0, 0}},
		{"wanted, only on a disk", true, true, nil, false, false, "not kept", [4]int{1, 0, 1, 0}},
		{"wanted, only on a disk, asked for", true, true, nil, false, true, "missing", [4]int{1, 0, 1, 0}},
		{"not wanted, there", false, true, &known, true, false, hashOf("a"), [4]int{0, 0, 0, 1}},
		{"not wanted, not there", false, true, &known, false, false, "not kept", [4]int{0, 0, 0, 1}},
		{"not wanted, only on a disk", false, true, nil, false, true, "not kept", [4]int{0, 0, 0, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newArrWorld(t)
			item := arrFilm(7, 70, tc.wanted)
			if tc.file {
				item.Copies = []keep.ImportCopy{{File: 3, Size: 9}}
			}
			if tc.came != nil {
				w.came[3] = *tc.came
			}
			if tc.there {
				w.has(hashOf("a"), "x", sized("a.mkv", 9))
			}
			sum := w.begin("radarr", item)
			if got := [4]int{sum.Films, sum.Files, sum.Disk, sum.Unwanted}; got != tc.summary {
				t.Errorf("summary %+v", sum)
			}
			w.confirm("radarr", keep.ImportConfirm{Disk: tc.disk})
			if got := w.of(film); got != tc.want || w.left("radarr") != 0 {
				t.Errorf("got %s, %d left", got, w.left("radarr"))
			}
		})
	}
}

// signal is a show of n seasons with three episodes each, all out, and specials.
func (w *arrWorld) signal(seasons int) {
	w.episodes = core.EpisodeList{Show: arrShow, Title: "Signal", Listed: true}
	for s := 0; s <= seasons; s++ {
		w.episodes.Seasons = append(w.episodes.Seasons, core.ListedSeason{Season: s, Count: 3, Whole: true})
		for e := 1; e <= 3; e++ {
			w.episodes.Episodes = append(w.episodes.Episodes, core.ListedEpisode{Key: core.EpisodeKey(5, s, e), IDs: core.IDs{TVDB: int64(1000 + 10*s + e)}, Season: s, Episode: e, AirDate: executionTime.AddDate(-1, s, e)})
		}
	}
}

func arrEpisode(s, e int, wanted bool, file int) keep.ImportEpisode {
	return keep.ImportEpisode{TVDB: int64(1000 + 10*s + e), Season: s, Episode: e, Wanted: wanted, File: file}
}

func signalPack(s int) (files []debrid.KeepFile) {
	for e := 1; e <= 3; e++ {
		files = append(files, sized(fmt.Sprintf("Signal.S%02dE%02d.mkv", s, e), int64(10*s+e)))
	}
	return files
}

func signalItem(wanted bool, p keep.Policy) keep.ImportItem {
	return keep.ImportItem{Item: 4, ImportTitle: keep.ImportTitle{Name: "Signal", Show: true, Folder: "/shows/Signal", IDs: core.IDs{TVDB: 5}, Wanted: wanted, Shows: p}}
}

// A show comes with its flags, and each episode gets its own file of the pack, which is
// read once. Nothing is searched.
func TestImportShow(t *testing.T) {
	w := newArrWorld(t)
	w.signal(3)
	w.has(hashOf("a"), "Signal.S01-GRP", signalPack(1)...)
	w.shows[4] = []keep.ImportEpisode{
		arrEpisode(0, 1, true, 0),                                                          // the one special that is wanted
		arrEpisode(1, 1, true, 11), arrEpisode(1, 2, true, 12), arrEpisode(1, 3, true, 13), // all there
		arrEpisode(2, 1, false, 0), arrEpisode(2, 2, true, 0), arrEpisode(2, 3, true, 23), // one off, one missing, one only on a disk
		arrEpisode(3, 1, false, 31), arrEpisode(3, 2, false, 32), arrEpisode(3, 3, false, 0), // not wanted, the first two have a file and one of them is there
		{TVDB: 9, Season: 1, Episode: 9, Wanted: true},
	}
	for _, id := range []int{11, 12, 13} {
		w.came[id] = keep.ImportCopy{Hash: hashOf("a")}
	}
	w.came[31], w.came[32] = keep.ImportCopy{Hash: hashOf("c")}, keep.ImportCopy{Hash: hashOf("d")}
	w.has(hashOf("c"), "Signal.S03E01", signalPack(3)[0])
	sum := w.begin("sonarr", signalItem(true, keep.Policy{Seasons: []int{1, 2}}))
	if sum.Shows != 1 || sum.Episodes != 7 || sum.Files != 3 || sum.Disk != 1 || sum.Unwanted != 2 || len(sum.Unknown) != 1 || !slices.Equal(sum.Unknown[0].Episodes, []string{"S01E09"}) {
		t.Fatalf("summary %+v", sum)
	}
	w.confirm("sonarr", keep.ImportConfirm{Profiles: map[int]string{0: "Best"}})
	want := map[core.RatingKey]string{
		core.EpisodeKey(5, 0, 1): "", core.EpisodeKey(5, 0, 2): "not kept",
		core.EpisodeKey(5, 1, 1): hashOf("a"), core.EpisodeKey(5, 1, 2): hashOf("a"), core.EpisodeKey(5, 1, 3): hashOf("a"),
		core.EpisodeKey(5, 2, 1): "not kept", core.EpisodeKey(5, 2, 2): "", core.EpisodeKey(5, 2, 3): "not kept",
		core.EpisodeKey(5, 3, 1): hashOf("c"), core.EpisodeKey(5, 3, 2): "not kept", core.EpisodeKey(5, 3, 3): "not kept",
	}
	for key, want := range want {
		if got := w.of(key); got != want {
			t.Errorf("%d: %s, want %s", key, got, want)
		}
	}
	if w.left("sonarr") != 0 || w.reads["one item aaaa"] != 1 {
		t.Errorf("%d left, %v read", w.left("sonarr"), w.reads)
	}
	if k := must(w.Store.Find(t.Context(), arrShow, keep.ScopeShow, keep.AutoSlot)); k.Profile != "Best" {
		t.Errorf("profile %s", k.Profile)
	}
	for ep := 1; ep <= 3; ep++ {
		if b := must(w.Store.Bindings(t.Context(), must(w.Store.Find(t.Context(), core.EpisodeKey(5, 1, ep), keep.ScopeTitle, keep.AutoSlot)).ID))[0]; b.FilePath != fmt.Sprintf("Signal.S01E%02d.mkv", ep) {
			t.Errorf("episode %d has %s", ep, b.FilePath)
		}
	}
}

// A show that is not wanted is kept for what is found of it and nothing else, or not at
// all.
func TestImportShowNotWanted(t *testing.T) {
	for _, there := range []bool{true, false} {
		w := newArrWorld(t)
		w.signal(1)
		w.shows[4] = []keep.ImportEpisode{arrEpisode(1, 1, false, 11), arrEpisode(1, 2, false, 12), arrEpisode(1, 3, false, 0)}
		w.came[11], w.came[12] = keep.ImportCopy{Hash: hashOf("a")}, keep.ImportCopy{Hash: hashOf("b")}
		if there {
			w.has(hashOf("a"), "Signal.S01E01", signalPack(1)[0])
		}
		w.begin("sonarr", signalItem(false, keep.Policy{All: true, Future: true}))
		w.confirm("sonarr", keep.ImportConfirm{})
		k, err := w.Store.Find(t.Context(), arrShow, keep.ScopeShow, keep.AutoSlot)
		if there != (err == nil) || w.left("sonarr") != 0 {
			t.Fatalf("there %t: kept %v, %d left", there, err, w.left("sonarr"))
		}
		if !there {
			continue
		}
		var p keep.ShowPolicy
		check(t, p.UnmarshalJSON(k.Monitor))
		if p.All || p.Future || p.Specials || len(p.Seasons) != 0 || w.of(core.EpisodeKey(5, 1, 1)) != hashOf("a") || w.of(core.EpisodeKey(5, 1, 2)) != "not kept" {
			t.Errorf("policy %+v, %s, %s", p, w.of(core.EpisodeKey(5, 1, 1)), w.of(core.EpisodeKey(5, 1, 2)))
		}
	}
}

// What is kept already stays as it is, whatever the server says of it.
func TestImportLeavesWhatIsKept(t *testing.T) {
	w := newArrWorld(t)
	w.signal(1)
	ctx := t.Context()
	must(w.Store.Add(ctx, keep.Keep{TitleKey: film, Profile: "Mine"}, keep.Reason{Reason: "owner", Source: "2"}))
	must(w.Store.Add(ctx, keep.Keep{TitleKey: arrShow, Scope: keep.ScopeShow, Profile: "Mine", Monitor: []byte(`{"seasons":[1],"future":false}`)}, keep.Reason{Reason: "owner", Source: "2"}))
	must(dbOf(w.Store).ExecContext(ctx, `UPDATE keep_titles SET look_at=NULL`)) // its pass was
	before := must(w.Store.List(ctx))
	w.came[3] = keep.ImportCopy{Hash: hashOf("a")}
	w.has(hashOf("a"), "x", sized("a.mkv", 9))
	sum := w.begin("both", arrFilm(7, 70, true, keep.ImportCopy{File: 3, Size: 9}), signalItem(true, keep.Policy{All: true, Future: true}), arrFilm(8, 71, true))
	if sum.Kept != 2 || sum.Films != 1 {
		t.Fatalf("summary %+v", sum)
	}
	w.confirm("both", keep.ImportConfirm{Profiles: map[int]string{4: "Theirs"}})
	after := must(w.Store.List(ctx))
	if w.left("both") != 0 || len(after) != 3 || w.of(core.MovieKey(71)) != "missing" {
		t.Fatalf("%d left, %+v", w.left("both"), after)
	}
	for i, k := range before {
		if fmt.Sprintf("%+v", k) != fmt.Sprintf("%+v", after[i]) || len(must(w.Store.Reasons(ctx, k.ID))) != 1 {
			t.Errorf("%+v became %+v", k, after[i])
		}
	}
}

// What is found can be a torrent that Keep holds for another title: it is held once, on the
// one route it has, and the other title stays as it is.
func TestImportOntoAHeldTorrent(t *testing.T) {
	w := newArrWorld(t)
	ctx := t.Context()
	w.signal(1)
	w.has(hashOf("a"), "Signal.S01-GRP", signalPack(1)...)
	w.has(hashOf("b"), "x", sized("a.mkv", 9))
	w.came[3], w.came[4], w.came[11] = keep.ImportCopy{Hash: hashOf("b")}, keep.ImportCopy{Hash: hashOf("b")}, keep.ImportCopy{Hash: hashOf("a")}
	// A person has the second episode from it, which Ether added.
	two := must(w.Store.Add(ctx, keep.Keep{TitleKey: core.EpisodeKey(5, 1, 2), Profile: "Mine"}, keep.Reason{Reason: "owner", Source: "2"}))
	hold := must(w.Store.PutHold(ctx, keep.Hold{Protocol: core.ProtocolTorrent, ContentKey: hashOf("a"), VaultKey: string(vault.TorrentKey(hashOf("a"))), Name: "Signal.S01-GRP"}))
	check(t, w.Store.PutRoute(ctx, keep.Route{HoldID: hold.ID, ProviderID: arrOne, AccountFP: arrOne + " user", ItemID: "item aaaa", Origin: keep.OriginAdded, Status: keep.RoutePresent, Selection: keep.Selection{All: true}, SeenAt: executionTime}))
	b := must(w.Store.Bindings(ctx, two.ID))[0]
	check(t, w.Store.Bind(ctx, keep.Binding{KeepID: two.ID, KeepRevision: two.Revision, TitleKey: two.TitleKey, Revision: b.Revision, HoldID: hold.ID, BoundBy: keep.BoundByAdd, FilePath: "Signal.S01E02.mkv", BoundAt: executionTime}))
	before := must(w.Store.Bindings(ctx, two.ID))[0]

	w.shows[4] = []keep.ImportEpisode{arrEpisode(1, 1, true, 11), arrEpisode(1, 2, true, 0), arrEpisode(1, 3, true, 0)}
	w.begin("both", signalItem(true, keep.Policy{All: true, Future: true}), arrFilm(7, 70, true, keep.ImportCopy{File: 3, Size: 9}), arrFilm(8, 71, true, keep.ImportCopy{File: 4, Size: 9}))
	w.confirm("both", keep.ImportConfirm{})
	for key, want := range map[core.RatingKey]string{film: hashOf("b"), core.MovieKey(71): hashOf("b"), core.EpisodeKey(5, 1, 1): hashOf("a"), core.EpisodeKey(5, 1, 3): ""} {
		if got := w.of(key); got != want {
			t.Errorf("%d: %s, want %s", key, got, want)
		}
	}
	if after := must(w.Store.Bindings(ctx, two.ID))[0]; fmt.Sprintf("%+v", after) != fmt.Sprintf("%+v", before) {
		t.Errorf("the person's copy: %+v, was %+v", after, before)
	}
	var holds, routes, whole int
	check(t, dbOf(w.Store).QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM keep_holds),(SELECT COUNT(*) FROM keep_routes),(SELECT COUNT(*) FROM keep_routes WHERE item_id='item aaaa' AND status='present')`).Scan(&holds, &routes, &whole))
	if holds != 2 || routes != 2 || whole != 1 {
		t.Errorf("%d holds on %d routes, %d whole", holds, routes, whole)
	}
}

// A second import brings what is new alone, and of two servers with one film the first
// one's counts.
func TestImportAgainAndFromTwo(t *testing.T) {
	w := newArrWorld(t)
	w.has(hashOf("a"), "x", sized("a.mkv", 9))
	w.came[3] = keep.ImportCopy{Hash: hashOf("a")}
	one := arrFilm(7, 70, true, keep.ImportCopy{File: 3, Size: 9})
	check(t, w.service.BeginImport(t.Context(), arrOwner, "hd", []keep.ImportItem{one}))
	check(t, w.service.BeginImport(t.Context(), arrOwner, "uhd", []keep.ImportItem{one}))
	w.next()
	w.confirm("hd", keep.ImportConfirm{Profiles: map[int]string{4: "First"}})
	w.confirm("uhd", keep.ImportConfirm{Profiles: map[int]string{4: "Second"}})
	if k := must(w.Store.Find(t.Context(), film, keep.ScopeTitle, keep.AutoSlot)); k.Profile != "First" || w.of(film) != hashOf("a") || w.left("uhd") != 0 {
		t.Fatalf("%+v", k)
	}
	sum := w.begin("hd", one, arrFilm(8, 71, true))
	if sum.Kept != 1 || sum.Films != 1 {
		t.Errorf("again: %+v", sum)
	}
	w.confirm("hd", keep.ImportConfirm{})
	if got := w.of(core.MovieKey(71)); got != "missing" || len(must(w.Store.List(t.Context()))) != 2 {
		t.Error(got)
	}
}

// What goes on failing once an import is confirmed: ten times in a row end the look, and
// then the title is an ordinary missing one, or left out if it cannot be kept. Only an
// account that cannot be read is waited for as long as it takes.
func TestImportWhatGoesOnFailing(t *testing.T) {
	const turns = 10
	one := keep.ImportCopy{File: 3, Size: 9}
	wanted, unwanted := arrFilm(7, 70, true, one), arrFilm(7, 70, false, one)
	show, first := signalItem(true, keep.Policy{All: true, Future: true}), core.EpisodeKey(5, 1, 1)
	stale := func(w *arrWorld, failed func()) {
		w.RemovalStarted = func(context.Context, string, string, string) (bool, error) {
			failed()
			return false, keep.ErrStale
		}
	}
	episodes := func(why error) func(*arrWorld, func()) {
		return func(w *arrWorld, failed func()) {
			w.lists = func() error { failed(); return why }
		}
	}
	for _, tc := range []struct {
		name  string
		item  keep.ImportItem
		key   core.RatingKey
		fails func(w *arrWorld, failed func())
		want  string
		times int // that it failed, 0 for without an end
		waits []string
	}{
		{"a film, stale", wanted, film, stale, "missing", turns, nil},
		{"a film that is not wanted, stale", unwanted, film, stale, "not kept", turns, nil},
		{"a show, stale", show, first, stale, "", turns, nil},
		{"a film whose files are not told", wanted, film, func(w *arrWorld, failed func()) {
			w.accounts[0].Files = func(context.Context, string, string) ([]debrid.KeepFile, error) { failed(); return nil, errDown }
		}, "missing", turns, nil},
		{"a film without a profile", wanted, film, func(w *arrWorld, failed func()) {
			w.service.ProfileFor = func(context.Context, int64, core.RatingKey) (string, error) { failed(); return "", core.ErrNotFound }
		}, "not kept", turns + 1, nil},
		{"a show the catalogue does not know", show, first, episodes(core.ErrNotFound), "not kept", turns + 1, nil},
		{"a show, and the catalogue does not answer", show, first, episodes(errDown), "not kept", turns + 1, nil},
		{"a film, and the account cannot be read", wanted, film, func(w *arrWorld, _ func()) {
			w.accounts[0].Err = errDown
			w.accounts[0].Files = func(context.Context, string, string) ([]debrid.KeepFile, error) { return nil, errDown }
		}, "not kept", 0, []string{arrOne}},
		{"a film, and the names cannot be read", withoutHash(wanted), film, func(w *arrWorld, _ func()) { w.names[0].Err = errDown }, "not kept", 0, []string{arrOne}},
		{"a show, and the account asks for time", show, first, func(w *arrWorld, _ func()) {
			w.accounts[0].Files = func(context.Context, string, string) ([]debrid.KeepFile, error) {
				return nil, debrid.ErrRateLimited
			}
		}, "not kept", 0, []string{arrOne}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newArrWorld(t)
			w.signal(1)
			w.has(hashOf("a"), "Signal.S01-GRP", signalPack(1)...)
			w.has(hashOf("b"), "x", sized("a.mkv", 9))
			w.shows[4] = []keep.ImportEpisode{arrEpisode(1, 1, true, 11)}
			w.came[11], w.came[3] = keep.ImportCopy{Hash: hashOf("a")}, keep.ImportCopy{Hash: hashOf("b")}
			if tc.item.Name == noHash {
				w.came[3] = keep.ImportCopy{Name: "A.Film.2020-GRP"}
			}
			at, times := executionTime, 0
			w.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return at, nil })
			w.begin("one", tc.item)
			tc.fails(w, func() { times++ })
			w.term()
			check(t, w.service.ConfirmImport(t.Context(), arrOwner, "one", keep.ImportConfirm{}))
			var sum keep.ImportSummary
			for range 3 * turns {
				w.next()
				if s, err := w.service.Import(t.Context(), arrOwner, "one"); err == nil {
					sum = s
				}
				at = at.Add(11 * time.Minute)
			}
			if got := w.of(tc.key); got != tc.want || times != tc.times || (w.left("one") > 0) != (tc.times == 0) {
				t.Errorf("%q, %d left, failed %d times", got, w.left("one"), times)
			}
			if !slices.Equal(sum.WaitsFor, tc.waits) {
				t.Errorf("waits for %v", sum.WaitsFor)
			}
			if tc.waits == nil {
				return
			}
			// It goes on once the account can be read again.
			w.accounts[0].Err, w.names[0].Err = nil, nil
			w.accounts[0].Files = func(_ context.Context, hash, _ string) ([]debrid.KeepFile, error) { return w.files[hash], nil }
			w.term()
			w.next()
			if got := w.of(tc.key); got == "not kept" || w.left("one") != 0 {
				t.Errorf("%q afterwards, %d left", got, w.left("one"))
			}
		})
	}
}

const noHash = "A Film Without A Hash"

func withoutHash(i keep.ImportItem) keep.ImportItem {
	i.Name = noHash
	return i
}

// An import that is cut off at any point goes on where it was. Every piece is done by
// another term, and one of the answers it gets or of the bindings it writes is missing:
// what the piece did before that stays.
func TestImportGoesOnAfterARestart(t *testing.T) {
	down := errors.New("cut")
	run := func(t *testing.T, cut int) (points int) {
		w := newArrWorld(t)
		w.signal(1)
		w.has(hashOf("a"), "Signal.S01-GRP", signalPack(1)...)
		w.has(hashOf("b"), "x", sized("a.mkv", 9))
		w.shows[4] = []keep.ImportEpisode{arrEpisode(1, 1, true, 11), arrEpisode(1, 2, true, 12), arrEpisode(1, 3, true, 13)}
		for _, id := range []int{11, 12, 13} {
			w.came[id] = keep.ImportCopy{Hash: hashOf("a")}
		}
		w.came[3] = keep.ImportCopy{Hash: hashOf("b")}
		ctx, at := t.Context(), executionTime
		w.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return at, nil })
		w.ask = func() error {
			if points++; points-1 == cut {
				return down
			}
			return nil
		}
		defer w.Store.OnEvidenceTx(func(context.Context, *sql.Tx, []string) error { return w.ask() })()
		check(t, w.service.BeginImport(ctx, arrOwner, "both", []keep.ImportItem{signalItem(true, keep.Policy{All: true, Future: true}), arrFilm(7, 70, true, keep.ImportCopy{File: 3, Size: 9})}))
		confirmed := false
		for range 60 {
			w.term()
			did, _, err := w.turn.Next(ctx)
			if err != nil && !errors.Is(err, down) {
				t.Fatal(err)
			}
			if !did && !confirmed {
				confirmed = true
				check(t, w.service.ConfirmImport(ctx, arrOwner, "both", keep.ImportConfirm{}))
			}
			at = at.Add(11 * time.Minute)
		}
		if w.left("both") != 0 || w.of(film) != hashOf("b") {
			t.Fatalf("%d left, film %s", w.left("both"), w.of(film))
		}
		for ep := 1; ep <= 3; ep++ {
			if got := w.of(core.EpisodeKey(5, 1, ep)); got != hashOf("a") {
				t.Errorf("episode %d: %s", ep, got)
			}
		}
		return points
	}
	points := run(t, -1)
	if points < 10 {
		t.Fatalf("%d points", points)
	}
	for cut := range points {
		t.Run(fmt.Sprint(cut), func(t *testing.T) { run(t, cut) })
	}
}
