package stream

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/braedonsaunders/ether/internal/archive/archivetest"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
	"github.com/braedonsaunders/ether/internal/vault"
)

// LearnLayout gives what playback learns by opening the same posting, and
// the file playback would open comes first. Nothing of it is left behind.
func TestLearnLayoutIsPlaybacks(t *testing.T) {
	one, two := mkvBytes(1, 300_000), mkvBytes(2, 200_000)
	rar := func(members ...archivetest.RARFile) ([]string, map[string][]byte) {
		files := map[string][]byte{}
		var order []string
		for i, v := range buildRAR(t, members, archivetest.RAROptions{Version: 5, VolumeSize: 50_000}) {
			name := fmt.Sprintf("Show.S01.part%02d.rar", i+1)
			files[name], order = v, append(order, name)
		}
		return order, files
	}
	for _, tc := range []struct {
		name    string
		post    func() ([]string, map[string][]byte)
		episode int
		first   string
	}{
		{"film", func() ([]string, map[string][]byte) {
			return []string{"Movie.mkv"}, map[string][]byte{"Movie.mkv": one}
		}, 0, "Movie.mkv"},
		{"episode without a number", func() ([]string, map[string][]byte) {
			return []string{"a8f3.mkv"}, map[string][]byte{"a8f3.mkv": one}
		}, 2, "a8f3.mkv"},
		{"pack", func() ([]string, map[string][]byte) {
			return []string{"Show.S01E01.mkv", "Show.S01E02.mkv"}, map[string][]byte{"Show.S01E01.mkv": one, "Show.S01E02.mkv": two}
		}, 2, "Show.S01E02.mkv"},
		{"film in an archive", func() ([]string, map[string][]byte) {
			return rar(archivetest.RARFile{Name: "Movie.mkv", Data: one})
		}, 0, "Movie.mkv"},
		{"season in an archive", func() ([]string, map[string][]byte) {
			return rar(archivetest.RARFile{Name: "Show.S01E01.mkv", Data: one}, archivetest.RARFile{Name: "Show.S01E02.mkv", Data: two})
		}, 2, "Show.S01E02.mkv"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := nntptest.Start(t, nntptest.Options{})
			order, files := tc.post()
			posting, err := srv.Post(files, 2000, nntptest.PostOptions{Order: order})
			if err != nil {
				t.Fatal(err)
			}
			record := func() *vault.Record {
				doc, err := nzb.Parse(posting.NZB)
				if err != nil {
					t.Fatal(err)
				}
				if tc.episode > 0 {
					doc.Meta = map[string][]string{nzb.MetaEpisode: {nzb.EpisodeHint{Season: 1, Episode: tc.episode, SingleOK: true}.String()}}
				}
				return &vault.Record{Key: vault.ContentKey(doc), Kind: vault.KindUsenet, NZB: doc}
			}
			learned := make(chan vault.Layout, 2)
			e := newTestEngine(t, checkFetcher(t, srv), nil, Options{OnLayout: func(_ string, l vault.Layout) { learned <- l }})
			got, err := e.LearnLayout(t.Context(), record(), nil, idle)
			if err != nil {
				t.Fatal(err)
			}
			if got.Members[0].Name != tc.first {
				t.Fatal("first member:", got.Members[0].Name)
			}
			if len(learned) != 0 || e.relLRU.Len() != 0 {
				t.Fatal("it reported a layout or kept a release")
			}
			src, err := e.OpenRecord(t.Context(), "play", record())
			if err != nil {
				t.Fatal(err)
			}
			defer src.Close()
			if want := <-learned; !reflect.DeepEqual(*got, want) {
				t.Fatalf("got  %+v\nplay %+v", got.Members, want.Members)
			}
			rec := record()
			rec.Layout = got
			if res, err := e.CheckMember(t.Context(), rec, MemberCheck{Member: got.Members[0], Whole: true}); err != nil || res.Verdict != core.CopyOK {
				t.Fatal(res, err)
			}
			srv.Remove(posting.Files[0].Segments[0].MessageID)
			fresh := newTestEngine(t, checkFetcher(t, srv), nil, Options{})
			if _, err := fresh.LearnLayout(t.Context(), record(), nil, idle); tc.name == "film" && !errors.Is(err, core.ErrArticleMissing) {
				t.Fatal("missing first article:", err)
			}
			_ = fresh.Close()
			if _, err := fresh.LearnLayout(context.Background(), record(), nil, idle); !errors.Is(err, ErrClosed) {
				t.Fatal("closed engine:", err)
			}
		})
	}
}

func idle() bool { return false }

// Once somebody plays, a layout is read no further, and no request is sent for
// it. While it is read, no playback can join one of its articles.
func TestLearnLayoutYields(t *testing.T) {
	srv := nntptest.Start(t, nntptest.Options{})
	posting, err := srv.Post(map[string][]byte{"Show.S01E01.mkv": mkvBytes(1, 90_000), "Show.S01E02.mkv": mkvBytes(2, 90_000)}, 2000, nntptest.PostOptions{})
	if err != nil {
		t.Fatal(err)
	}
	doc, err := nzb.Parse(posting.NZB)
	if err != nil {
		t.Fatal(err)
	}
	rec := &vault.Record{Key: vault.ContentKey(doc), Kind: vault.KindUsenet, NZB: doc}
	e := newTestEngine(t, checkFetcher(t, srv), nil, Options{})
	if _, err := e.LearnLayout(t.Context(), rec, nil, func() bool { return true }); !errors.Is(err, core.ErrPlaybackFirst) {
		t.Fatal(err)
	}
	if n := srv.Stats().Commands["BODY"]; n != 0 {
		t.Fatalf("%d articles asked for while somebody plays", n)
	}
	asked := 0
	_, err = e.LearnLayout(t.Context(), rec, nil, func() bool {
		asked++
		e.mu.Lock()
		defer e.mu.Unlock()
		if len(e.articleFlights) != 0 {
			t.Error("a playback could wait for an article of it")
		}
		return asked > 1
	})
	if n := srv.Stats().Commands["BODY"]; !errors.Is(err, core.ErrPlaybackFirst) || n != 1 {
		t.Fatalf("%d articles, %v", n, err)
	}
}
