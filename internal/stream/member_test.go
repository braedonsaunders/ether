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
		keeps int // files of the narrowed document
	}{
		{"files", map[string][]byte{"Show.S01E01.mkv": one, "Show.S01E02.mkv": two}, []string{"Show.S01E01.mkv", "Show.S01E02.mkv"}, 1},
		{"archive", rars, order, len(order)},
	} {
		srv := nntptest.Start(t, nntptest.Options{})
		rec, posting := savedPosting(t, srv, 2000, tc.order, tc.files)
		rec.XML = posting.NZB
		payload, ok := rec.MemberNZB("Show.S01E02.mkv")
		if !ok {
			t.Fatal(tc.name, "no document")
		}
		narrow, err := nzb.Parse(payload)
		if err != nil || len(narrow.Files) != tc.keeps {
			t.Fatalf("%s: %d files, %v", tc.name, len(narrow.Files), err)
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
