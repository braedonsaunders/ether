package stream

import (
	"bytes"
	"fmt"
	"io"
	"maps"
	"testing"

	"github.com/braedonsaunders/ether/internal/archive/archivetest"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
	"github.com/braedonsaunders/ether/internal/vault"
)

// The file a payload names is played, or none: neither the hints for the episode nor
// the size choose another, with the stored layout and without it.
func TestPlaysTheNamedMember(t *testing.T) {
	one, two := mkvBytes(1, 300_000), mkvBytes(2, 200_000)
	members := []archivetest.RARFile{{Name: "Show.S01E01.mkv", Data: one}, {Name: "Show.S01E02.mkv", Data: two}}
	rars := map[string][]byte{}
	var order []string
	for i, v := range buildRAR(t, members, archivetest.RAROptions{Version: 5, VolumeSize: 50_000}) {
		name := fmt.Sprintf("Show.S01.part%02d.rar", i+1)
		rars[name], order = v, append(order, name)
	}
	for _, tc := range []struct {
		name  string
		files map[string][]byte
		order []string
	}{
		{"files", map[string][]byte{"Show.S01E01.mkv": one, "Show.S01E02.mkv": two}, []string{"Show.S01E01.mkv", "Show.S01E02.mkv"}},
		{"archive", rars, order},
	} {
		srv := nntptest.Start(t, nntptest.Options{})
		rec, posting := savedPosting(t, srv, 2000, tc.order, tc.files)
		rec.XML = posting.NZB
		payload, ok := rec.MemberNZB("Show.S01E02.mkv")
		if !ok {
			t.Fatal(tc.name, "no document")
		}
		if _, ok := rec.MemberNZB("Show.S01E03.mkv"); ok {
			t.Error(tc.name, "a file that is not there")
		}
		hinted := *rec.NZB
		hinted.Meta = maps.Clone(hinted.Meta)
		if hinted.Meta == nil {
			hinted.Meta = map[string][]string{}
		}
		hinted.Meta[nzb.MetaEpisode] = []string{nzb.EpisodeHint{Season: 1, Episode: 1}.String()}
		for _, layout := range []*vault.Layout{rec.Layout, nil} {
			e := newTestEngine(t, checkFetcher(t, srv), nil, Options{})
			src, err := e.OpenRecordAlias(t.Context(), "play", "vault:x", &vault.Record{NZB: &hinted, Layout: layout}, payload)
			if err != nil {
				t.Fatalf("%s, layout %v: %v", tc.name, layout != nil, err)
			}
			got, err := io.ReadAll(io.NewSectionReader(src, 0, src.Size()))
			if err != nil || !bytes.Equal(got, two) {
				t.Errorf("%s, layout %v: %d bytes, %v", tc.name, layout != nil, len(got), err)
			}
			src.Close()
			// The check before a play asks for its own articles alone.
			first := posting.Files[0].Segments[0].MessageID
			srv.SetFault(func(_, arg string) nntptest.Fault {
				if arg == first {
					return nntptest.Fault{Code: 430, Text: "no such article"}
				}
				return nntptest.Fault{}
			})
			ok, err := e.CheckRelease(t.Context(), "", payload)
			if alone := tc.name == "files"; ok != alone {
				t.Errorf("%s: healthy %v, %v", tc.name, ok, err)
			}
			srv.SetFault(nil)
		}
	}
}

// The named file is played when it is the only one too, though its name says nothing
// or something else than the title that asks.
func TestPlaysTheOnlyMember(t *testing.T) {
	data := mkvBytes(1, 300_000)
	archived := func(member string) (files map[string][]byte, order []string) {
		files = map[string][]byte{}
		for i, v := range buildRAR(t, []archivetest.RARFile{{Name: member, Data: data}}, archivetest.RAROptions{Version: 5, VolumeSize: 50_000}) {
			name := fmt.Sprintf("Post.part%02d.rar", i+1)
			files[name], order = v, append(order, name)
		}
		return files, order
	}
	numbered, numberedSet := archived("Show.S01E07.mkv")
	opaque, opaqueSet := archived("a8f3.mkv")
	hints := map[string]string{
		nzb.MetaEpisode: nzb.EpisodeHint{Season: 1, Episode: 2}.String(),
		nzb.MetaMovie:   nzb.MovieHint{Titles: []string{"Another"}, Year: 1999, WantedLanguages: []string{"en"}}.String(),
	}
	for _, tc := range []struct {
		file  string
		files map[string][]byte
		order []string
	}{{"Show.S01E07.mkv", map[string][]byte{"Show.S01E07.mkv": data}, []string{"Show.S01E07.mkv"}}, {"Show.S01E07.mkv", numbered, numberedSet}, {"a8f3.mkv", opaque, opaqueSet}, {"a8f3.mkv", map[string][]byte{"a8f3.mkv": data}, []string{"a8f3.mkv"}}} {
		for meta, hint := range hints {
			srv := nntptest.Start(t, nntptest.Options{})
			rec, _ := savedPosting(t, srv, 2000, tc.order, tc.files)
			payload, ok := rec.MemberNZB(tc.file)
			if !ok {
				t.Fatal("no document")
			}
			hinted := *rec.NZB
			if hinted.Meta = maps.Clone(hinted.Meta); hinted.Meta == nil {
				hinted.Meta = map[string][]string{}
			}
			hinted.Meta[meta] = []string{hint}
			for _, layout := range []*vault.Layout{rec.Layout, nil} {
				src, err := newTestEngine(t, checkFetcher(t, srv), nil, Options{}).OpenRecordAlias(t.Context(), "play", "vault:x", &vault.Record{NZB: &hinted, Layout: layout}, payload)
				if err != nil {
					t.Errorf("%s of %d, %s, layout %v: %v", tc.file, len(tc.files), meta, layout != nil, err)
					continue
				}
				if got, err := io.ReadAll(io.NewSectionReader(src, 0, src.Size())); err != nil || !bytes.Equal(got, data) {
					t.Errorf("%s, %s: %d bytes, %v", tc.file, meta, len(got), err)
				}
				src.Close()
			}
			if hinted.Meta[meta] == nil {
				t.Error("the record's own document was changed")
			}
		}
	}
}

// A layout is read anew for the file that is known already, wherever in the posting
// it is, and for no other.
func TestLearnsTheLayoutOfAFile(t *testing.T) {
	one, two := mkvBytes(1, 300_000), mkvBytes(2, 200_000)
	files, order := map[string][]byte{"Show.S01E01.mkv": one, "Show.S01E02.mkv": two}, []string{"Show.S01E01.mkv", "Show.S01E02.mkv"}
	inArchive, volumes := map[string][]byte{}, []string(nil)
	for i, v := range buildRAR(t, []archivetest.RARFile{{Name: order[0], Data: one}, {Name: order[1], Data: two}}, archivetest.RAROptions{Version: 5, VolumeSize: 50_000}) {
		name := fmt.Sprintf("Show.S01.part%02d.rar", i+1)
		inArchive[name], volumes = v, append(volumes, name)
	}
	// The first spans all volumes, the second has its place behind the end of it.
	most, mostSets := map[string][]byte{}, []string(nil)
	for i, v := range buildRAR(t, []archivetest.RARFile{{Name: order[0], Data: mkvBytes(3, 900_000)}, {Name: order[1], Data: mkvBytes(4, 5_000)}}, archivetest.RAROptions{Version: 5, VolumeSize: 50_000}) {
		name := fmt.Sprintf("Large.part%02d.rar", i+1)
		most[name], mostSets = v, append(mostSets, name)
	}
	apart, sets := map[string][]byte{}, []string(nil) // an archive for each
	for i, member := range order {
		for j, v := range buildRAR(t, []archivetest.RARFile{{Name: member, Data: files[member]}}, archivetest.RAROptions{Version: 5, VolumeSize: 50_000}) {
			name := fmt.Sprintf("set%d.part%02d.rar", i, j+1)
			apart[name], sets = v, append(sets, name)
		}
	}
	for _, tc := range []struct {
		name  string
		files map[string][]byte
		order []string
	}{{"files", files, order}, {"archive", inArchive, volumes}, {"archives", apart, sets}, {"archive of one large file", most, mostSets}} {
		srv := nntptest.Start(t, nntptest.Options{})
		rec, _ := savedPosting(t, srv, 2000, tc.order, tc.files)
		rec.Layout = nil
		doc := *rec.NZB // the title has another number now
		doc.Meta = map[string][]string{nzb.MetaEpisode: {nzb.EpisodeHint{Season: 1, Episode: 1}.String()}}
		rec.NZB = &doc
		for i, file := range append(order, "Show.S01E03.mkv") {
			target, ok := rec.NamedNZB(file)
			if !ok {
				t.Fatal("no document")
			}
			l, err := newTestEngine(t, checkFetcher(t, srv), nil, Options{}).LearnLayout(t.Context(), rec, target, nil)
			if there := i < 2; there != (err == nil) || there && l.Members[0].Name != file {
				t.Errorf("%s, %s: %+v, %v", tc.name, file, l, err)
			}
		}
	}

	// Where the posted names say nothing of it, it can be in any of the files. Those
	// are not left out for a number that the title has now.
	srv := nntptest.Start(t, nntptest.Options{})
	rec, _ := savedPosting(t, srv, 2000, order, files)
	target, _ := rec.NZB.SubsetMeta(func(*nzb.File) bool { return true }, map[string]string{nzb.MetaMember: nzb.MemberHint{Name: order[1], Files: []int{0, 1}}.String()})
	doc := *rec.NZB
	doc.Meta = map[string][]string{nzb.MetaEpisode: {nzb.EpisodeHint{Season: 1, Episode: 9}.String()}}
	l, err := newTestEngine(t, checkFetcher(t, srv), nil, Options{}).LearnLayout(t.Context(), &vault.Record{NZB: &doc}, target, nil)
	if err != nil || l.Members[0].Name != order[1] {
		t.Errorf("in one of several files: %+v, %v", l, err)
	}
}
