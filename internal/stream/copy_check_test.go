package stream

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/archive/archivetest"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/usenet"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
	"github.com/braedonsaunders/ether/internal/vault"
)

// savedPosting posts files, plays the release once and returns the record a
// vault would keep, with the layout playback learned.
func savedPosting(t *testing.T, srv *nntptest.Server, partSize int, order []string, files map[string][]byte) (*vault.Record, *nntptest.Posting) {
	t.Helper()
	posting, err := srv.Post(files, partSize, nntptest.PostOptions{Order: order})
	if err != nil {
		t.Fatal(err)
	}
	learned := make(chan vault.Layout, 1)
	e := newTestEngine(t, checkFetcher(t, srv), nil, Options{OnLayout: func(_ string, l vault.Layout) { learned <- l }})
	src := openSource(t, e, "saved", posting.NZB)
	defer src.Close()
	l := <-learned
	doc, err := nzb.Parse(posting.NZB)
	if err != nil {
		t.Fatal(err)
	}
	return &vault.Record{NZB: doc, Layout: &l}, posting
}

func checkFetcher(t *testing.T, srv *nntptest.Server) *usenet.Fetcher {
	t.Helper()
	f := usenet.New([]config.UsenetProvider{srv.Provider("only", 8)}, usenet.Options{MinIdle: -1, KeepAlive: -1})
	t.Cleanup(func() { _ = f.Close() })
	return f
}

func savedMember(t *testing.T, rec *vault.Record, name string) vault.Member {
	t.Helper()
	for _, m := range rec.Layout.Members {
		if m.Name == name {
			return m
		}
	}
	t.Fatalf("no member %q in %+v", name, rec.Layout.Members)
	return vault.Member{}
}

// A member is missing when an article is gone that holds its bytes or the
// header of a volume it uses. Nothing else in the posting matters, and a part
// the NZB does not list is missing without asking.
func TestCheckMemberAsksForItsOwnArticles(t *testing.T) {
	const part = 2000
	one, two := mkvBytes(1, 300_000), mkvBytes(2, 300_000)
	pack := func() ([]string, map[string][]byte) {
		return []string{"Show.S01E01.mkv", "Show.S01E02.mkv", "Show.vol0+1.par2"},
			map[string][]byte{"Show.S01E01.mkv": one, "Show.S01E02.mkv": two, "Show.vol0+1.par2": randBytes(3, 20_000)}
	}
	rars := func(members ...archivetest.RARFile) func() ([]string, map[string][]byte) {
		return func() ([]string, map[string][]byte) {
			files := map[string][]byte{}
			var order []string
			for i, v := range buildRAR(t, members, archivetest.RAROptions{Version: 5, VolumeSize: 50_000}) {
				name := fmt.Sprintf("Show.S01.part%02d.rar", i+1)
				files[name], order = v, append(order, name)
			}
			return order, files
		}
	}
	single := rars(archivetest.RARFile{Name: "Movie.mkv", Data: one})
	season := rars(archivetest.RARFile{Name: "Show.S01E01.mkv", Data: one}, archivetest.RARFile{Name: "Show.S01E02.mkv", Data: two})
	type hole struct{ file, part int }
	for _, tc := range []struct {
		name   string
		post   func() ([]string, map[string][]byte)
		member string
		gone   []hole // no longer on the server
		gap    []hole // not listed in the NZB either
		sample bool   // the first sample already finds it
		want   core.CopyVerdict
		at     hole
	}{
		{name: "plain", post: pack, member: "Show.S01E01.mkv", want: core.CopyOK},
		{name: "plain, first article", post: pack, member: "Show.S01E01.mkv", gone: []hole{{0, 1}}, sample: true, want: core.CopyMissing, at: hole{0, 1}},
		{name: "plain, inside", post: pack, member: "Show.S01E01.mkv", gone: []hole{{0, 72}}, want: core.CopyMissing, at: hole{0, 72}},
		{name: "plain, last article", post: pack, member: "Show.S01E01.mkv", gone: []hole{{0, 150}}, sample: true, want: core.CopyMissing, at: hole{0, 150}},
		{name: "pack, another episode damaged", post: pack, member: "Show.S01E02.mkv", gone: []hole{{0, 1}, {0, 72}, {0, 150}}, want: core.CopyOK},
		{name: "pack, recovery file damaged", post: pack, member: "Show.S01E02.mkv", gone: []hole{{2, 1}, {2, 5}}, want: core.CopyOK},
		{name: "pack, gap in this episode", post: pack, member: "Show.S01E02.mkv", gap: []hole{{1, 72}}, sample: true, want: core.CopyMissing, at: hole{1, 72}},
		{name: "pack, gap in another episode", post: pack, member: "Show.S01E02.mkv", gap: []hole{{0, 72}}, want: core.CopyOK},
		{name: "archive", post: single, member: "Movie.mkv", want: core.CopyOK},
		{name: "archive, volume header", post: single, member: "Movie.mkv", gone: []hole{{3, 1}}, sample: true, want: core.CopyMissing, at: hole{3, 1}},
		{name: "archive, inside a volume", post: single, member: "Movie.mkv", gone: []hole{{4, 11}}, want: core.CopyMissing, at: hole{4, 11}},
		{name: "archive of a season", post: season, member: "Show.S01E02.mkv", want: core.CopyOK},
		{name: "archive of a season, volume of the first episode only", post: season, member: "Show.S01E02.mkv", gone: []hole{{0, 1}, {0, 11}, {3, 7}}, want: core.CopyOK},
		{name: "archive of a season, volume of the second episode only", post: season, member: "Show.S01E01.mkv", gone: []hole{{8, 1}, {8, 11}, {11, 1}}, want: core.CopyOK},
		// Volume 6 ends the first episode and starts the second.
		{name: "archive of a season, shared volume, its own half", post: season, member: "Show.S01E02.mkv", gone: []hole{{6, 24}}, want: core.CopyMissing, at: hole{6, 24}},
		{name: "archive of a season, shared volume, the other half", post: season, member: "Show.S01E01.mkv", gone: []hole{{6, 24}}, want: core.CopyOK},
		{name: "archive of a season, shared volume, its header", post: season, member: "Show.S01E02.mkv", gone: []hole{{6, 1}}, sample: true, want: core.CopyMissing, at: hole{6, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := nntptest.Start(t, nntptest.Options{})
			order, files := tc.post()
			rec, posting := savedPosting(t, srv, part, order, files)
			m := savedMember(t, rec, tc.member)
			id := func(h hole) string { return posting.Files[h.file].Segments[h.part-1].MessageID }
			for _, h := range slices.Concat(tc.gone, tc.gap) {
				srv.Remove(id(h))
			}
			for _, h := range tc.gap {
				f := rec.NZB.Files[h.file]
				f.Segments = slices.DeleteFunc(f.Segments, func(s nzb.Segment) bool { return s.Number == h.part })
			}
			e := newTestEngine(t, checkFetcher(t, srv), nil, Options{})
			stats := srv.Stats().Commands["STAT"]
			check := func(c MemberCheck) MemberResult {
				t.Helper()
				c.Member = m
				got, err := e.CheckMember(t.Context(), rec, c)
				if err != nil {
					t.Fatal(err)
				}
				return got
			}
			sample, want := check(MemberCheck{}), core.CopyOK
			if tc.sample {
				want = core.CopyMissing
			}
			if sample.Verdict != want {
				t.Errorf("sample: %+v, want %v", sample, want)
			}
			whole := check(MemberCheck{Whole: true, EveryProvider: true})
			if whole.Verdict != tc.want {
				t.Fatalf("whole: %+v, want %v", whole, tc.want)
			}
			if tc.want == core.CopyOK {
				if whole.Missing != nil || whole.Asked <= sample.Asked || sample.Asked == 0 {
					t.Fatalf("sample asked %d, whole asked %d (%+v)", sample.Asked, whole.Asked, whole.Missing)
				}
				return
			}
			if got := whole.Missing; got == nil || got.File != tc.at.file || got.Part != tc.at.part {
				t.Fatalf("missing %+v, want %+v", got, tc.at)
			}
			if len(tc.gap) > 0 {
				if n := srv.Stats().Commands["STAT"] - stats; n != 0 || whole.Missing.ID != "" {
					t.Fatalf("a gap in the NZB cost %d questions (%+v)", n, whole.Missing)
				}
				return
			}
			if whole.Missing.ID != id(tc.at) {
				t.Fatalf("missing ID %q, want %q", whole.Missing.ID, id(tc.at))
			}
			// The moving sample comes to it as well.
			for round := 0; ; round++ {
				if check(MemberCheck{Round: round}).Verdict == core.CopyMissing {
					break
				}
				if round > 150 {
					t.Fatal("no round of the sample found it")
				}
			}
		})
	}
}

// An article counts as the member's only when it holds some of its bytes
// whatever the listed sizes hide, and every article that may hold some is
// asked for. The parts here have any size, any encoding overhead yEnc can
// have and some a wrong size in the list; the check sees the listed sizes, the volume's size and, sometimes, the
// size of the first article.
func TestMemberArticlesSureAndDoubtful(t *testing.T) {
	const kb = 1000
	rng := rand.New(rand.NewPCG(1, 2))
	same := func(int) int64 { return 700 * kb }
	for _, tc := range []struct {
		name     string
		part     func(i int) int64 // decoded size
		overhead func() float64
		zero     int    // every so many parts are listed with size 0
		uncount  bool   // no part count in the subject
		cut      int    // parts at the end the NZB does not list
		tail     string // what the check makes of that by the listed sizes alone
		listed   func(i int, bytes int64) int64
		known    bool // only with the size of the first article known
		narrow   bool // the doubt stays within a few percent of the articles
	}{
		{name: "one size", part: same, overhead: func() float64 { return 0.031 }, narrow: true},
		{name: "one size, uneven escapes", part: same, overhead: func() float64 { return 0.016 + rng.Float64()/25 }, narrow: true},
		{name: "one size, no part count", part: same, overhead: func() float64 { return 0.031 }, uncount: true},
		{name: "two sizes an eighth apart", part: func(i int) int64 { return (700 - 80*int64(i/60%2)) * kb }, overhead: func() float64 { return 0.031 }},
		{name: "sizes hidden by the escapes", part: func(i int) int64 { return (700 - 15*int64(i/60%2)) * kb }, overhead: func() float64 { return 0.01 + rng.Float64()/20 }},
		{name: "any size", part: func(int) int64 { return 1 + rng.Int64N(700*kb) }, overhead: func() float64 { return rng.Float64() / 17 }},
		{name: "listed as decoded", part: same, overhead: func() float64 { return 0 }},
		{name: "a size of 0 here and there", part: same, overhead: func() float64 { return 0.031 }, zero: 7},
		{name: "every size 0", part: same, overhead: func() float64 { return 0.031 }, zero: 1},
		{name: "a few parts cut off, no part count", part: same, overhead: func() float64 { return 0.031 }, uncount: true, cut: 2},
		{name: "many parts cut off, no part count", part: same, overhead: func() float64 { return 0.031 }, uncount: true, cut: 30, tail: "doubtful"},
		{name: "many parts cut off, no part count, a size of 0", part: same, overhead: func() float64 { return 0.031 }, uncount: true, cut: 30, zero: 50},
		{name: "one listed a tenth too small", part: same, overhead: func() float64 { return 0.03 }, listed: func(i int, n int64) int64 { return n - n/10*int64(1-min(1, (i+40)%41)) }},
		{name: "one listed a little too small", part: same, overhead: func() float64 { return 0.02 }, listed: func(i int, n int64) int64 { return n - n*2/33*int64(1-min(1, (i+40)%41)) }},
		{name: "listed at random, no part count", part: same, overhead: func() float64 { return 0.03 }, uncount: true, listed: func(i int, n int64) int64 { return n * (40 + rng.Int64N(50)) / 100 }},
		{name: "all listed too small, no part count", part: same, overhead: func() float64 { return 0.03 }, uncount: true, known: true, listed: func(i int, n int64) int64 { return n * 7 / 10 }},
		{name: "a small first part, no part count", part: func(i int) int64 { return (700 - 350*int64(1-min(1, i))) * kb }, overhead: func() float64 { return 0.03 }, uncount: true},
		{name: "one listed twice as large", part: same, overhead: func() float64 { return 0.03 }, listed: func(i int, n int64) int64 { return n + n*int64(1-min(1, (i+1)%41)) }},
		{name: "a small part cut off, no part count", part: func(i int) int64 { return (700 - 600*int64(i/118)) * kb }, overhead: func() float64 { return 0.03 }, uncount: true, cut: 1},
	} {
		for _, head := range []string{"known", "unknown", "wrong"} {
			if tc.known && head != "known" {
				continue
			}
			t.Run(tc.name+", head "+head, func(t *testing.T) {
				const count = 120
				f := &nzb.File{Name: "a.rar", ExpectedSegments: count}
				if tc.uncount {
					f.ExpectedSegments = 0
				}
				starts := []int64{0}
				for i := range count {
					n := tc.part(i)
					if i == count-1 {
						n = n/3 + 1
					}
					starts = append(starts, starts[i]+n)
					if i >= count-tc.cut {
						continue
					}
					seg := nzb.Segment{Number: i + 1, MessageID: fmt.Sprintf("%d@x", i), Bytes: n + int64(float64(n)*tc.overhead()) + rng.Int64N(500)}
					if tc.listed != nil {
						seg.Bytes = tc.listed(i, seg.Bytes)
					}
					if tc.zero > 0 && i%tc.zero == 0 {
						seg.Bytes = 0
					}
					f.Segments = append(f.Segments, seg)
				}
				size := starts[count]
				v := vault.VolumeLayout{File: 0, Size: size, Verified: true}
				switch head {
				case "known":
					v.HeadSize = int(starts[1])
				case "wrong":
					v.HeadSize = int(3 * starts[1])
				}
				rec := &vault.Record{NZB: &nzb.NZB{Files: []*nzb.File{f}}, Layout: &vault.Layout{Volumes: []vault.VolumeLayout{v}}}
				edges := []int64{0, 1, 50, size / 3, size/3 + 1, size / 2, starts[40], starts[40] - 1, starts[80], starts[1], starts[2] - 1, starts[3] - 1, starts[count-2], size - 50, size - 1}
				for range 20 {
					edges = append(edges, rng.Int64N(size))
				}
				worst := 0
				for _, off := range edges {
					for _, last := range edges {
						if off > last {
							continue
						}
						m := vault.Member{Name: "a.mkv", Stored: true, Size: last - off + 1, Extents: []vault.Extent{{File: 0, Offset: off, Size: last - off + 1}}}
						vols, err := memberArticles(rec, m)
						if err != nil {
							t.Fatal(err)
						}
						asked, doubtful := map[int]bool{0: true}, 0
						for i, p := range vols[0].parts {
							if vols[0].slots[i].msgID != fmt.Sprintf("%d@x", p.part-1) {
								t.Fatalf("slot %d is part %d, not %s", i, p.part, vols[0].slots[i].msgID)
							}
							asked[p.part-1] = true
							if !p.sure {
								doubtful++
							} else if p.part > 1 && (starts[p.part-1] > last || starts[p.part] <= off) {
								t.Fatalf("[%d,%d]: part %d is not the member's", off, last, p.part)
							}
						}
						for i := range count - tc.cut {
							if starts[i] <= last && starts[i+1] > off && !asked[i] {
								t.Fatalf("[%d,%d]: part %d is not asked for", off, last, i+1)
							}
						}
						if last-off+1 == size && doubtful > 0 {
							t.Fatalf("%d articles of a whole volume are in doubt", doubtful)
						}
						worst = max(worst, doubtful)
						end := ""
						for _, p := range vols[0].unlisted {
							if p.part != count-tc.cut+1 {
								t.Fatalf("part %d is not listed", p.part)
							}
							if end = "doubtful"; p.sure {
								end = "sure"
							}
						}
						if tc.cut == 0 && end != "" || end == "sure" && last < starts[count-tc.cut] {
							t.Fatalf("[%d,%d]: a %s end of the list", off, last, end)
						}
						if last == size-1 {
							want := tc.tail
							switch {
							case head == "known" && tc.cut > 0:
								want = "sure" // no part is larger than the first
							case head == "wrong":
								want = end // whatever its other sizes say
							}
							if end != want {
								t.Fatalf("[%d,%d]: the list ends early: %q, want %q", off, last, end, want)
							}
						}
					}
				}
				if tc.narrow && head != "wrong" && worst > count/10+2 { // the two are the parts next to it
					t.Errorf("%d of %d articles in doubt", worst, count)
				}
			})
		}
	}
}

// Two stretches of one volume are the member's, what lies between is not.
func TestMemberArticlesLeavesOutWhatLiesBetween(t *testing.T) {
	const part = 700_000
	f := &nzb.File{Name: "a.rar", ExpectedSegments: 100}
	for i := range 100 {
		f.Segments = append(f.Segments, nzb.Segment{Number: i + 1, MessageID: fmt.Sprintf("%d@x", i), Bytes: part * 103 / 100})
	}
	rec := &vault.Record{NZB: &nzb.NZB{Files: []*nzb.File{f}}, Layout: &vault.Layout{Volumes: []vault.VolumeLayout{{Size: 100 * part, Verified: true}}}}
	vols, err := memberArticles(rec, vault.Member{Name: "a.mkv", Stored: true, Size: 20 * part, Extents: []vault.Extent{
		{File: 0, Offset: 10 * part, Size: 10 * part}, {File: 0, Offset: 80 * part, Size: 10 * part}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(vols) != 1 {
		t.Fatalf("%d volumes", len(vols))
	}
	for _, p := range vols[0].parts {
		if p.part > 25 && p.part < 76 {
			t.Errorf("part %d is asked for", p.part)
		}
	}
	if n := len(vols[0].parts); n < 21 || n > 35 {
		t.Errorf("%d articles", n)
	}
}

// Parts that are not cut to one size: where they begin is known only about, and
// every part that has a byte of the member is asked for.
func TestMemberArticlesOfUnevenParts(t *testing.T) {
	decoded := []int64{700_000, 710_000, 690_000}
	f := &nzb.File{Name: "a.rar", ExpectedSegments: len(decoded)}
	var total int64
	for i, n := range decoded {
		f.Segments = append(f.Segments, nzb.Segment{Number: i + 1, MessageID: fmt.Sprintf("%d@x", i), Bytes: n*103/100 + int64(i)})
		total += n
	}
	rec := &vault.Record{NZB: &nzb.NZB{Files: []*nzb.File{f}}, Layout: &vault.Layout{Volumes: []vault.VolumeLayout{{Size: total, Verified: true, HeadSize: 700_000}}}}
	for start := int64(0); start < total; start += 5000 {
		const size = 1000
		vols, err := memberArticles(rec, vault.Member{Name: "a.mkv", Stored: true, Size: size, Extents: []vault.Extent{{Offset: start, Size: size}}})
		if err != nil {
			t.Fatal(err)
		}
		asked := map[int]bool{}
		for _, p := range vols[0].parts {
			asked[p.part] = true
		}
		at := int64(0)
		for i, n := range decoded {
			if start < at+n && start+size > at && !asked[i+1] {
				t.Errorf("a member at %d: part %d is not asked for", start, i+1)
			}
			at += n
		}
	}
}

// Round 0 asks for exactly what playback's check asks for, body reads
// included; the rounds after it reach every article once a gap was walked.
func TestMemberSampleMovesOverEveryArticle(t *testing.T) {
	for _, tc := range []struct {
		name  string
		parts []int // articles per volume
	}{
		{"one article", []int{1}},
		{"small", []int{9}},
		{"one file", []int{1000}},
		{"large file", []int{9660}},
		{"volumes", []int{70, 70, 70, 70, 12}},
		{"many volumes", slices.Repeat([]int{60}, 80)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEngine(t, newFakeFetcher(), nil, Options{})
			doc := &nzb.NZB{}
			m := vault.Member{Name: "a.mkv", Stored: true}
			total := 0
			for i, n := range tc.parts {
				f := &nzb.File{Index: i, Name: fmt.Sprintf("a.part%03d.rar", i+1)}
				for p := range n {
					f.Segments = append(f.Segments, nzb.Segment{Number: p + 1, Bytes: 1000, MessageID: fmt.Sprintf("%d.%d@x", i, p)})
				}
				doc.Files = append(doc.Files, f)
				m.Extents = append(m.Extents, vault.Extent{File: i, Size: int64(n) * 1000})
				m.Size += int64(n) * 1000
				total += n
			}
			vols, err := memberArticles(&vault.Record{NZB: doc, Layout: &vault.Layout{Members: []vault.Member{m}}}, m)
			if err != nil {
				t.Fatal(err)
			}
			play, _, _ := e.healthProbes(newRelease(e, "x", doc).files, 0)
			refs, body := e.memberSample(vols, 0)
			if len(refs) != len(play) {
				t.Fatalf("%d samples, playback takes %d", len(refs), len(play))
			}
			for i, p := range play {
				if refs[i].pf.idx != p.ref.pf.idx || refs[i].slot != p.ref.slot || body[i] != p.body {
					t.Fatalf("sample %d is %d.%d body=%v, playback's is %d.%d body=%v", i, refs[i].pf.idx, refs[i].slot, body[i], p.ref.pf.idx, p.ref.slot, p.body)
				}
			}
			seen := map[slotRef]bool{}
			for round := range 300 {
				refs, _ := e.memberSample(vols, round)
				once := map[slotRef]bool{}
				for _, r := range refs {
					if once[r] {
						t.Fatalf("round %d asks twice for %d.%d", round, r.pf.idx, r.slot)
					}
					once[r], seen[r] = true, true
				}
				if len(refs) > len(play)+len(play)/4 {
					t.Fatalf("round %d takes %d samples, playback %d", round, len(refs), len(play))
				}
			}
			if len(seen) != total {
				t.Fatalf("300 rounds asked for %d of %d articles", len(seen), total)
			}
		})
	}
}

// Every step within a gap is taken once before one comes again, and a few
// rounds already reach both halves of it.
func TestRoundStepWalksTheGap(t *testing.T) {
	for n := 1; n <= 400; n++ {
		seen := map[int]bool{}
		for round := range n {
			seen[roundStep(round, n)] = true
			if round == 2 && n >= 8 && slices.Max(slices.Collect(maps.Keys(seen))) < n/2 {
				t.Fatalf("gap %d: three rounds stay in its first half", n)
			}
		}
		if len(seen) != n || roundStep(0, n) != 0 {
			t.Fatalf("gap %d: %d steps in %d rounds", n, len(seen), n)
		}
	}
}

// A record that does not say where the member is cannot be checked; that is
// an error, not an answer about its articles.
func TestCheckMemberNeedsAUsableLayout(t *testing.T) {
	doc := &nzb.NZB{Files: []*nzb.File{{Name: "a.mkv", Segments: []nzb.Segment{{Number: 1, Bytes: 100, MessageID: "a@x"}}}}}
	good := vault.Member{Name: "a.mkv", Size: 90, Stored: true, Extents: []vault.Extent{{File: 0, Size: 90}}}
	layout := &vault.Layout{Volumes: []vault.VolumeLayout{{File: 0, Size: 90}}}
	with := func(f func(*vault.Member)) vault.Member {
		m := good
		m.Extents = slices.Clone(good.Extents)
		f(&m)
		return m
	}
	srv := nntptest.Start(t, nntptest.Options{})
	closed := New(checkFetcher(t, srv), nil, Options{}, nil)
	_ = closed.Close()
	e := newTestEngine(t, checkFetcher(t, srv), nil, Options{})
	exe := &nzb.NZB{Files: []*nzb.File{{Name: "a.exe", Info: nzb.Classify("a.exe"), Segments: doc.Files[0].Segments}}}
	for _, tc := range []struct {
		name string
		e    *Engine
		rec  *vault.Record
		m    vault.Member
		want error
	}{
		{"no record", e, nil, good, ErrNoSavedLayout},
		{"a torrent", e, &vault.Record{Torrent: &vault.Torrent{}}, good, ErrNoSavedLayout},
		{"no layout", e, &vault.Record{NZB: doc}, good, ErrNoSavedLayout},
		{"compressed", e, &vault.Record{NZB: doc, Layout: layout}, with(func(m *vault.Member) { m.Stored = false }), ErrNoSavedLayout},
		{"no extents", e, &vault.Record{NZB: doc, Layout: layout}, with(func(m *vault.Member) { m.Extents = nil }), ErrNoSavedLayout},
		{"unknown file", e, &vault.Record{NZB: doc, Layout: layout}, with(func(m *vault.Member) { m.Extents[0].File = 1 }), ErrNoSavedLayout},
		{"past the volume", e, &vault.Record{NZB: doc, Layout: layout}, with(func(m *vault.Member) { m.Extents[0].Offset = 1 }), ErrNoSavedLayout},
		{"bytes left over", e, &vault.Record{NZB: doc, Layout: layout}, with(func(m *vault.Member) { m.Size = 91 }), ErrNoSavedLayout},
		{"an unknown volume", e, &vault.Record{NZB: doc, Layout: &vault.Layout{Volumes: []vault.VolumeLayout{{File: 4, Size: 90}}}}, good, ErrNoSavedLayout},
		{"an executable", e, &vault.Record{NZB: exe, Layout: layout}, good, core.ErrNotMediaFile},
		{"a fetcher that cannot check", newTestEngine(t, newFakeFetcher(), nil, Options{}), &vault.Record{NZB: doc, Layout: layout}, good, core.ErrSourceUnavailable},
		{"closed", closed, &vault.Record{NZB: doc, Layout: layout}, good, ErrClosed},
	} {
		got, err := tc.e.CheckMember(t.Context(), tc.rec, MemberCheck{Member: tc.m})
		if !errors.Is(err, tc.want) || got.Verdict != core.CopyUnclear {
			t.Errorf("%s: %+v, %v, want %v", tc.name, got, err, tc.want)
		}
	}
	if n := srv.Stats().Commands["STAT"]; n != 0 {
		t.Errorf("%d articles asked for", n)
	}
}

// What the sizes cannot settle stays unclear: a hole that may be another
// member's, and a list that ends early in a volume of uncertain size. A hole
// that is the member's for certain still decides.
func TestCheckMemberInDoubt(t *testing.T) {
	const part = 2000
	srv := nntptest.Start(t, nntptest.Options{})
	files := map[string][]byte{}
	var order []string
	members := []archivetest.RARFile{{Name: "Show.S01E01.mkv", Data: mkvBytes(1, 100_000)}, {Name: "Show.S01E02.mkv", Data: mkvBytes(2, 600_000)}}
	for i, v := range buildRAR(t, members, archivetest.RAROptions{Version: 5, VolumeSize: 600_000}) {
		name := fmt.Sprintf("Show.S01.part%02d.rar", i+1)
		files[name], order = v, append(order, name)
	}
	rec, posting := savedPosting(t, srv, part, order, files)
	m := savedMember(t, rec, "Show.S01E02.mkv")
	head := rec.Layout.Volumes[0].HeadSize
	rec.Layout.Volumes[0].HeadSize = 0
	vols, err := memberArticles(rec, m)
	if err != nil {
		t.Fatal(err)
	}
	// The second episode starts at about part 50 of 300.
	doubtful, sure := 0, 150
	for _, p := range vols[0].parts {
		if !p.sure {
			doubtful = p.part
		}
	}
	if doubtful == 0 || doubtful >= sure {
		t.Fatalf("doubtful articles of the shared volume: %+v", vols[0].parts)
	}
	listed := len(rec.NZB.Files[0].Segments)
	for _, tc := range []struct {
		name  string
		gone  []int // parts of the shared volume no longer on the server
		cut   int   // parts at its end the NZB does not list, nor a count
		head  bool  // the size of its first article is known
		want  core.CopyVerdict
		part  int
		asked bool
	}{
		{name: "a doubtful hole", gone: []int{doubtful}, want: core.CopyUnclear, part: doubtful, asked: true},
		{name: "a doubtful hole and a sure one", gone: []int{doubtful, sure}, want: core.CopyMissing, part: sure, asked: true},
		{name: "the list ends early", cut: 100, head: true, want: core.CopyMissing, part: listed - 99},
		{name: "the list ends early, sizes uncertain", cut: 100, want: core.CopyUnclear, part: listed - 99, asked: true},
		{name: "the list ends early, sizes uncertain, a sure hole", cut: 100, gone: []int{sure}, want: core.CopyMissing, part: sure, asked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			own := *rec.NZB.Files[0]
			own.Segments = own.Segments[:listed-tc.cut]
			doc, layout := *rec.NZB, *rec.Layout
			doc.Files = append([]*nzb.File{&own}, doc.Files[1:]...)
			layout.Volumes = slices.Clone(layout.Volumes)
			if tc.cut > 0 {
				own.ExpectedSegments = 0
			}
			if tc.head {
				layout.Volumes[0].HeadSize = head
			}
			gone := map[string]bool{}
			for _, n := range tc.gone {
				gone[posting.Files[0].Segments[n-1].MessageID] = true
			}
			srv.SetFault(func(cmd, arg string) nntptest.Fault {
				if gone[arg] {
					return nntptest.Fault{Code: 430, Text: "no such article"}
				}
				return nntptest.Fault{}
			})
			defer srv.SetFault(nil)
			stats := srv.Stats().Commands["STAT"]
			e := newTestEngine(t, checkFetcher(t, srv), nil, Options{})
			got, err := e.CheckMember(t.Context(), &vault.Record{NZB: &doc, Layout: &layout}, MemberCheck{Member: m, Whole: true})
			if err != nil {
				t.Fatal(err)
			}
			if got.Verdict != tc.want || got.Missing == nil || got.Missing.File != 0 || got.Missing.Part != tc.part {
				t.Fatalf("got %+v (%+v), want %v, part %d", got, got.Missing, tc.want, tc.part)
			}
			why := core.ErrCopyArticleUncertain
			if tc.cut > 0 {
				why = core.ErrCopyPartUnlisted
			}
			if (got.Why != nil) != (tc.want == core.CopyUnclear) || got.Why != nil && !errors.Is(got.Why, why) {
				t.Fatalf("why = %v", got.Why)
			}
			if asked := srv.Stats().Commands["STAT"] > stats; asked != tc.asked {
				t.Fatalf("asked: %v, want %v", asked, tc.asked)
			}
		})
	}
}

// heldChecker is a fetcher whose copy check only ends with its context.
type heldChecker struct {
	*fakeFetcher
	started chan struct{}
	ended   atomic.Bool
}

func (f *heldChecker) CheckCopy(ctx context.Context, _ core.CopyCheck) core.CopyResult {
	close(f.started)
	<-ctx.Done()
	for range 10_000 { // a Close that does not wait is through by then
		runtime.Gosched()
	}
	f.ended.Store(true)
	return core.CopyResult{Missing: -1, Why: ctx.Err()}
}

// A check ends with the engine, and Close waits for it.
func TestCheckMemberEndsWithTheEngine(t *testing.T) {
	doc := &nzb.NZB{Files: []*nzb.File{{Name: "a.mkv", Segments: []nzb.Segment{{Number: 1, Bytes: 100, MessageID: "a@x"}}}}}
	m := vault.Member{Name: "a.mkv", Size: 90, Stored: true, Extents: []vault.Extent{{File: 0, Size: 90}}}
	f := &heldChecker{fakeFetcher: newFakeFetcher(), started: make(chan struct{})}
	e := New(f, nil, Options{}, nil)
	verdict := make(chan MemberResult, 1)
	go func() {
		got, _ := e.CheckMember(t.Context(), &vault.Record{NZB: doc, Layout: &vault.Layout{}}, MemberCheck{Member: m})
		verdict <- got
	}()
	<-f.started
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	if !f.ended.Load() {
		t.Fatal("Close did not wait for the check")
	}
	if got := <-verdict; got.Verdict != core.CopyUnclear || !errors.Is(got.Why, context.Canceled) {
		t.Fatalf("got %+v", got)
	}
}

// contradicting is a fetcher that finds a provider to deny what it serves.
type contradicting struct{ *fakeFetcher }

func (contradicting) CheckCopy(context.Context, core.CopyCheck) core.CopyResult {
	return core.CopyResult{Verdict: core.CopyUnclear, Asked: 1, Missing: -1, Why: core.ErrCopyProviderContradicts}
}

// A part that is not listed keeps its own reason, whatever the providers say of
// the others: theirs can be accepted, and this never.
func TestUnlistedPartKeepsItsReason(t *testing.T) {
	for _, listed := range []bool{true, false} {
		f := &nzb.File{Name: "a.mkv", ExpectedSegments: 3}
		for i := range 3 {
			if listed || i != 1 {
				f.Segments = append(f.Segments, nzb.Segment{Number: i + 1, Bytes: 1000, MessageID: fmt.Sprintf("%d@x", i)})
			}
		}
		m := vault.Member{Name: "a.mkv", Size: 100, Stored: true, Extents: []vault.Extent{{File: 0, Offset: 850, Size: 100}}}
		rec := &vault.Record{NZB: &nzb.NZB{Files: []*nzb.File{f}}, Layout: &vault.Layout{Volumes: []vault.VolumeLayout{{Size: 2800}}}}
		got, err := newTestEngine(t, contradicting{newFakeFetcher()}, nil, Options{}).CheckMember(t.Context(), rec, MemberCheck{Member: m, Whole: true})
		want := core.ErrCopyProviderContradicts
		if !listed {
			want = core.ErrCopyPartUnlisted
		}
		if err != nil || got.Verdict != core.CopyUnclear || !errors.Is(got.Why, want) {
			t.Errorf("listed %v: %+v, %v", listed, got, err)
		}
	}
}
