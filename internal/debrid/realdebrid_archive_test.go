package debrid

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Real-Debrid's cache goes by the set of files, so a pack without an .mpeg
// must be asked for exactly as before. The third file is wanted in each.
func TestRealDebridSelectionWithoutMPEG(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files []string // one that starts with "0:" has no size
		want  string
	}{
		{"season", []string{"S/S01E01.mkv", "S/S01E02.mkv", "S/S01E03.mkv", "S/S01E04.mkv"}, "3,1,2,4"},
		{"every other video", []string{"a.mp4", "b.avi", "c.mkv", "d.m4v", "e.mpg", "f.MPG", "g.ts", "h.webm", "i.wmv"}, "3,1,2,4,5,6,7,8,9"},
		{"mpg wanted", []string{"a.mp4", "b.avi", "c.mpg", "d.mpg"}, "3,1,2,4"},
		{"ogv stays out", []string{"a.avi", "b.ogv", "c.mp4"}, "3,1"},
		{"extras and sidecars", []string{"Sample/sample.mkv", "a.srt", "b.mkv", "c.nfo", "d.jpg", "e.mkv"}, "3,6"},
		{"no size", []string{"0:a.mkv", "b.mkv", "c.mkv"}, "3,2"},
		{"mpeg in a name only", []string{"Film.mpeg.mkv", "Film.mpeg/b.mkv", "c.mkv", "mpeg.mkv"}, "3,1,2,4"},
		{"album", []string{"cover.jpg", "01.flac", "02.flac", "03.mp3", "video.mkv"}, "3,2,4"},
		{"books", []string{"cover.jpg", "01.epub", "02.mobi", "notes.nfo"}, "3,2"},
		{"comics", []string{"cover.png", "01.cbz", "02.cbr"}, "3,2"},
		{"no media", []string{"a.mkv", "b.iso", "c.iso"}, "3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var files []File
			for i, name := range tc.files {
				f := File{ID: strconv.Itoa(i + 1), Path: name, Size: 9}
				if name[:2] == "0:" {
					f.Path, f.Size = name[2:], 0
				}
				files = append(files, f)
			}
			if got := rdSelection(files, files[2]); got != tc.want {
				t.Errorf("selected %s, want %s", got, tc.want)
			}
		})
	}
}

// The first file is wanted. Only .mpeg changes the set sent for a pack.
func TestRealDebridPackSelection(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files []string
		want  string
	}{
		{"mpeg wanted", []string{"Film.mpeg", "Film.mp4", "Film_512kb.mp4"}, "1"},
		{"mpeg sibling", []string{"Film.mp4", "Film.MPEG", "Film_512kb.mp4"}, "1,3"},
		{"ogv sibling unchanged", []string{"Film.avi", "Film.mp4", "Film.ogv"}, "1,2"},
		{"m4v and mp4 unchanged", []string{"Film.m4v", "Film.mp4"}, "1,2"},
		{"mpeg alone unchanged", []string{"Film.mpeg"}, "1"},
		{"mpg unchanged", []string{"Film.mpg", "Film.mp4"}, "1,2"},
	} {
		for _, caller := range []string{"play", KeepPurposeNew, KeepPurposeRestore, "account"} {
			t.Run(tc.name+"/"+caller, func(t *testing.T) {
				if caller == "account" {
					r := newRestoreRig(t, store.OpenTest(t), config.DebridRealDebrid)
					r.files = tc.files
					got, why, stop := r.mustBegin().Restore(testHash, "Film", true)
					if got != RestoreAdded || why != nil || stop != nil || len(r.items) != 1 {
						t.Fatalf("restore %s %v %v, %d items", got, why, stop, len(r.items))
					}
					if ids := r.items[0].selected; ids != tc.want {
						t.Errorf("selected %s, want %s", ids, tc.want)
					}
					return
				}
				a := newRDSelect(t, false, false, tc.files...)
				s := keepAll(a.f.service(nil, nil))
				if caller == "play" {
					if _, err := s.Acquire(core.WithExplicitPlay(t.Context()), keepFilm()); err != nil {
						t.Fatal(err)
					}
				} else {
					r, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: caller, Release: keepFilm(), Download: true}))
					if err != nil || r.Outcome != KeepReady {
						t.Fatalf("%+v %v", r, err)
					}
				}
				if got := a.selects(); !slices.Equal(got, []string{"77:" + tc.want}) {
					t.Errorf("selected %v, want %s", got, tc.want)
				}
			})
		}
	}
}

// A completed selection may have been made outside Ether. Judge the files
// returned, whatever Ether would select today.
func TestRealDebridFinishedLinks(t *testing.T) {
	for _, tc := range []struct {
		name           string
		files          []string
		links          int // -1: one that is empty
		plays, archive bool
	}{
		{"mpeg and two mp4s", []string{"Film.mpeg", "Film.mp4", "Film_512kb.mp4"}, 1, false, true},
		{"avi mp4 ogv", []string{"Film.avi", "Film.mp4", "Film.ogv"}, 1, false, true},
		{"m4v and mp4 unchanged", []string{"Film.m4v", "Film.mp4"}, 2, true, false},
		{"mpeg alone unchanged", []string{"Film.mpeg"}, 1, true, false},
		{"no link unchanged", []string{"Film.mkv", "Other.mkv"}, 0, false, false},
		{"one missing unchanged", []string{"Film.mkv", "Other.mkv", "Third.mkv"}, 2, false, false},
		{"empty link unchanged", []string{"Film.mkv", "Other.mkv"}, -1, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newRDSelect(t, false, false, tc.files...)
			a.chosen = []string{"1", "2", "3"}
			a.edit = func(info *rdInfo) {
				if tc.links < 0 {
					info.Links = []string{""}
				} else {
					info.Links = info.Links[:tc.links]
				}
			}
			s := a.f.service(nil, nil)
			_, err := s.Acquire(core.WithExplicitPlay(t.Context()), keepFilm())
			if (err == nil) != tc.plays || errors.Is(err, errProviderZipped) != tc.archive || errors.Is(err, core.ErrNotCached) != tc.archive {
				t.Errorf("play: %v", err)
			}
			if tc.archive && s.Status().Providers[0].Failures != 0 {
				t.Errorf("counted against the service: %+v", s.Status().Providers)
			}
			if a.f.adds.Load() != 1 || a.f.removes.Load() != 0 || len(a.selects()) != 0 {
				t.Errorf("adds %d removes %d selections %v", a.f.adds.Load(), a.f.removes.Load(), a.selects())
			}
		})
	}
}

func TestRealDebridArchiveFailsOver(t *testing.T) {
	a := newRDSelect(t, false, false, "Film.mp4", "Other.mp4")
	a.edit = func(info *rdInfo) {
		if len(info.Links) > 1 {
			info.Links = info.Links[:1]
		}
	}
	b := newRDSelect(t, false, false, "Film.mp4")
	s := NewService(config.Debrid{CachedOnly: true, RemoveUncached: true, Providers: []config.DebridProvider{
		{ID: "first", Kind: config.DebridRealDebrid, Enabled: true, APIKey: testKey, Priority: 1},
		{ID: "second", Kind: config.DebridRealDebrid, Enabled: true, APIKey: testKey + "-second", Priority: 2},
	}}, Options{NewProvider: func(c config.DebridProvider, _ ProviderOptions) (Provider, error) {
		url := a.f.url
		if c.ID == "second" {
			url = b.f.url
		}
		return newRealDebrid(c.APIKey, fastOpts(url)), nil
	}})
	t.Cleanup(s.Close)
	for range 2 {
		got, err := s.Acquire(core.WithExplicitPlay(t.Context()), keepFilm())
		if p, _ := DecodePayload(got); err != nil || p.Provider != "second" {
			t.Fatalf("served by %q: %v", p.Provider, err)
		}
	}
	if a.f.adds.Load() != 1 || a.f.removes.Load() != 0 || b.f.adds.Load() != 1 || s.Status().Providers[0].Failures != 0 {
		t.Fatalf("adds %d and %d, removes %d, failures %d", a.f.adds.Load(), b.f.adds.Load(), a.f.removes.Load(), s.Status().Providers[0].Failures)
	}
}

func TestRealDebridArchiveLeavesNoAnswer(t *testing.T) {
	for _, tc := range []struct{ listed, private bool }{{listed: true}, {}, {listed: true, private: true}} {
		t.Run(fmt.Sprintf("%+v", tc), func(t *testing.T) {
			film := keepFilm()
			film.Private = tc.private
			r := newRestoreRig(t, store.OpenTest(t), config.DebridRealDebrid)
			r.files, r.archive = []string{"Film.mp4", "Other.mp4"}, true
			if tc.listed {
				r.items = []*restoredItem{{id: "77", hash: testHash, state: "downloaded", selected: "1,2"}}
			}
			ctx := core.WithExplicitPlay(t.Context())
			if _, err := r.Acquire(ctx, film); !errors.Is(err, core.ErrNotCached) || errors.Is(err, core.ErrPrivateUncached) != tc.private {
				t.Fatal(err)
			}
			if a := r.entryByID("account").api.answer(ctx, answerKey{hash: testHash}, r.now); a.verdict != "" {
				t.Errorf("remembered %+v", a)
			}
			if cached, known, _ := r.knownFor(ctx, "account", testHash); known && !cached {
				t.Error("remembered as not cached")
			}
			read := false
			r.onInfo = func() { read = true }
			if _, err := r.Acquire(ctx, film); !errors.Is(err, core.ErrNotCached) || !read || len(r.items) != 1 || r.deletes != 0 {
				t.Errorf("next play: %v, read %v, items %d, deletes %d", err, read, len(r.items), r.deletes)
			}
		})
	}
}

func TestRealDebridRenewal(t *testing.T) {
	for _, tc := range []struct {
		name            string
		selected, links int
		file, want      string
		err             error
	}{
		{"archive first", 2, 1, "1", "", errProviderZipped},
		{"archive last", 2, 1, "2", "", errProviderZipped},
		{"short still serves earlier file", 3, 2, "2", "2", nil},
		{"short still lacks last file", 3, 2, "3", "", ErrGone},
		{"extra unchanged", 2, 3, "2", "2", nil},
		{"split unchanged", 1, 2, "1", "1", nil},
		{"empty still gone", 1, 0, "1", "", ErrGone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := rdInfo{ID: "77", Hash: testHash, Status: "downloaded"}
			for i := 1; i <= tc.selected; i++ {
				info.Files = append(info.Files, rdFile{ID: i, Path: fmt.Sprintf("%d.mp4", i), Bytes: 99, Selected: 1})
			}
			for i := 1; i <= tc.links; i++ {
				info.Links = append(info.Links, "https://rd.example/"+strconv.Itoa(i))
			}
			f := newLifecycle(t, "realdebrid", "ready")
			intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
				switch r.URL.Path {
				case "/torrents/info/77":
					_ = json.NewEncoder(w).Encode(info)
				case "/unrestrict/link":
					if tc.want == "" || r.FormValue("link") != "https://rd.example/"+tc.want {
						t.Errorf("unexpected link %q", r.FormValue("link"))
					}
					fmt.Fprint(w, `{"download":"https://cdn.example/film","filesize":99}`)
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
				}
				return true
			})
			p := newRealDebrid(testKey, fastOpts(f.url))
			got, err := p.Link(t.Context(), Handle{TorrentID: "77", FileID: tc.file})
			if !errors.Is(err, tc.err) || tc.err == nil && got.URL != "https://cdn.example/film" {
				t.Fatalf("renewal %+v, %v", got, err)
			}
		})
	}
}
