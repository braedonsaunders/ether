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
	// Alone in its posting it is the document as it is stored.
	srv := nntptest.Start(t, nntptest.Options{})
	rec, posting := savedPosting(t, srv, 2000, []string{"Film.mkv"}, map[string][]byte{"Film.mkv": one})
	rec.XML = posting.NZB
	if payload, ok := rec.MemberNZB("Film.mkv"); !ok || !bytes.Equal(payload, posting.NZB) {
		t.Error("written anew")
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
	for _, tc := range []struct {
		name  string
		files map[string][]byte
		order []string
	}{{"files", files, order}, {"archive", inArchive, volumes}} {
		srv := nntptest.Start(t, nntptest.Options{})
		rec, _ := savedPosting(t, srv, 2000, tc.order, tc.files)
		rec.Layout = nil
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
}
