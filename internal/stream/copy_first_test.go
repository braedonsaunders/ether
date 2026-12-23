package stream

import (
	"fmt"
	"io"
	"testing"

	"github.com/braedonsaunders/ether/internal/archive/archivetest"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

// The article a read failed on is asked for by its body, whatever a provider
// claims of it. It counts only if it surely belongs to the member: the read can have
// been of another one of the posting.
func TestCheckMemberAsksForOneFirst(t *testing.T) {
	const part = 2000
	srv := nntptest.Start(t, nntptest.Options{})
	files := map[string][]byte{}
	var order []string
	members := []archivetest.RARFile{{Name: "Show.S01E01.mkv", Data: mkvBytes(1, 300_000)}, {Name: "Show.S01E02.mkv", Data: mkvBytes(2, 300_000)}}
	for i, v := range buildRAR(t, members, archivetest.RAROptions{Version: 5, VolumeSize: 700_000}) {
		name := fmt.Sprintf("Show.S01.part%02d.rar", i+1)
		files[name], order = v, append(order, name)
	}
	rec, posting := savedPosting(t, srv, part, order, files)
	rec.Layout.Volumes[0].HeadSize = 0 // the sizes say only about where a part is
	first, second := savedMember(t, rec, "Show.S01E01.mkv"), savedMember(t, rec, "Show.S01E02.mkv")
	vols, err := memberArticles(rec, second)
	if err != nil {
		t.Fatal(err)
	}
	doubtful, sure := 0, 240
	for _, p := range vols[0].parts {
		if !p.sure && doubtful == 0 {
			doubtful = p.part
		}
	}
	if doubtful == 0 || doubtful >= sure {
		t.Fatal("doubtful article:", doubtful)
	}
	gone := ""
	srv.SetFault(func(cmd, arg string) nntptest.Fault {
		if cmd == "BODY" && arg == gone { // STAT still claims it
			return nntptest.Fault{Code: 430, Text: "no such article"}
		}
		return nntptest.Fault{}
	})
	for _, tc := range []struct {
		name   string
		part   int
		ask    bool
		member int
		want   core.CopyVerdict
	}{
		{"claimed, and nobody asks for its body", sure, false, 2, core.CopyOK},
		{"claimed and gone", sure, true, 2, core.CopyMissing},
		{"one that need not be the member's", doubtful, true, 2, core.CopyUnclear},
		{"another member's", sure, true, 1, core.CopyOK},
	} {
		for _, whole := range []bool{true, false} {
			gone = posting.Files[0].Segments[tc.part-1].MessageID
			m := second
			if tc.member == 1 {
				m = first
			}
			check := MemberCheck{Member: m, Whole: whole}
			article := MissingArticle{ID: gone}
			if tc.ask {
				check.First = &article
			}
			e := newTestEngine(t, checkFetcher(t, srv), nil, Options{})
			got, err := e.CheckMember(t.Context(), rec, check)
			if err != nil || got.Verdict != tc.want || tc.want == core.CopyMissing && (got.Missing == nil || got.Missing.Part != tc.part) {
				t.Errorf("%s, whole %v: %+v (%+v), %v", tc.name, whole, got, got.Missing, err)
			}
			if needs, err := MemberNeeds(rec, m, article); err != nil || needs != (tc.member == 2) {
				t.Errorf("%s: needed %v, %v", tc.name, needs, err)
			}
		}
	}

	// Playback names the article.
	const read = 60 // of the first episode, which plays
	gone = posting.Files[0].Segments[read-1].MessageID
	srv.SetFault(func(cmd, arg string) nntptest.Fault {
		if arg == gone {
			return nntptest.Fault{Code: 430, Text: "no such article"}
		}
		return nntptest.Fault{}
	})
	named := make(chan string, 100)
	e := newTestEngine(t, checkFetcher(t, srv), nil, Options{OnMissing: func(_, a string) {
		select {
		case named <- a:
		default:
		}
	}})
	src := openSource(t, e, "play", posting.NZB)
	defer src.Close()
	_, _ = io.Copy(io.Discard, io.NewSectionReader(src, 0, src.Size()))
	for {
		select {
		case a := <-named:
			if a == gone {
				return
			}
		default:
			t.Fatal("the missing article was not named")
		}
	}
}
