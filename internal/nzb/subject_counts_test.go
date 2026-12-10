package nzb

import (
	"fmt"
	"strings"
	"testing"
)

// nzbFile renders one <file> with parts 1..n of the given size, the last one lastBytes.
func nzbFile(subject string, n int, size, lastBytes int64) string {
	var b strings.Builder
	attr := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;").Replace(subject)
	fmt.Fprintf(&b, "<file poster=\"p\" date=\"1636697361\" subject=\"%s\"><groups><group>alt.binaries.example</group></groups><segments>", attr)
	for i := 1; i <= n; i++ {
		bytes := size
		if i == n {
			bytes = lastBytes
		}
		fmt.Fprintf(&b, "<segment bytes=\"%d\" number=\"%d\">%s-%d@example</segment>", bytes, i, strings.NewReplacer(" ", "_", `"`, "_").Replace(subject[:12]), i)
	}
	b.WriteString("</segments></file>")
	return b.String()
}

func nzbDoc(files ...string) []byte {
	return []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb xmlns="http://www.newzbin.com/DTD/2003/nzb">` + strings.Join(files, "") + `</nzb>`)
}

const part = 768000

// The shape of a disguised post seen in the wild (names changed):
// every subject carries a random file counter and a random part total.
func disguisedPost() []byte {
	rel := "Artist-Album-WEB-2021-GROUP"
	subj := func(counter, file string, total int) string {
		return fmt.Sprintf(`%s [%s] "%s.%s" yEnc (1/%d)`, rel, counter, rel, file, total)
	}
	return nzbDoc(
		nzbFile(subj("1/18", "vol-01.par2", 27), 1, part, 5960),
		nzbFile(subj("5/5", "part01.rar", 34), 20, part, part),
		nzbFile(subj("25/39", "part02.rar", 47), 20, part, part),
		nzbFile(subj("22/23", "part03.rar", 43), 20, part, part),
		nzbFile(subj("1/1", "part04.rar", 12), 12, part, 308074),
		nzbFile(subj("3/4", "vol-02.par2", 19), 2, part, 6028),
		nzbFile(subj("9/38", "vol-04.par2", 33), 5, part, 17944),
	)
}

func TestScrambledSubjectCountsDoNotMakeACompletePostLookIncomplete(t *testing.T) {
	n, err := Parse(disguisedPost())
	if err != nil {
		t.Fatal(err)
	}
	// Repair files used to be dropped outright (their claimed totals exceed the sparse-index cap).
	if len(n.Files) != 7 {
		t.Fatalf("files = %d, want all 7", len(n.Files))
	}
	for _, f := range n.Files {
		if m := f.Missing(); len(m) != 0 {
			t.Errorf("%s: missing %d parts (first %d), want none", f.Name, len(m), m[0])
		}
		if f.SegmentCount() != len(f.Segments) {
			t.Errorf("%s: SegmentCount = %d, want %d", f.Name, f.SegmentCount(), len(f.Segments))
		}
	}
	for i, f := range n.Files {
		if f.Index != i {
			t.Errorf("%s: Index = %d, want %d", f.Name, f.Index, i)
		}
	}
}

func TestATruncatedPostStillLooksIncomplete(t *testing.T) {
	// Every volume stops at 20 full-size parts under the same honest total of 30.
	n, err := Parse(nzbDoc(
		nzbFile(`Some.Album [1/3] "Some.Album.part01.rar" yEnc (1/30)`, 20, part, part),
		nzbFile(`Some.Album [2/3] "Some.Album.part02.rar" yEnc (1/30)`, 20, part, part),
		nzbFile(`Some.Album [3/3] "Some.Album.part03.rar" yEnc (1/30)`, 20, part, part),
	))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range n.Files {
		if m := f.Missing(); len(m) != 10 || m[0] != 21 {
			t.Errorf("%s: missing = %v, want parts 21..30", f.Name, m)
		}
	}
}

func TestAGapInsideAFileIsNeverForgiven(t *testing.T) {
	doc := nzbDoc(
		`<file poster="p" date="1" subject="A [1/2] &quot;A.part01.rar&quot; yEnc (1/6)"><groups><group>g</group></groups><segments>`+
			`<segment bytes="768000" number="1">a1@x</segment><segment bytes="768000" number="2">a2@x</segment>`+
			`<segment bytes="768000" number="4">a4@x</segment><segment bytes="1000" number="5">a5@x</segment></segments></file>`,
		nzbFile(`A [2/2] "A.part02.rar" yEnc (1/9)`, 3, part, part),
	)
	n, err := Parse(doc)
	if err != nil {
		t.Fatal(err)
	}
	if m := n.Files[0].Missing(); len(m) != 2 || m[0] != 3 || m[1] != 6 {
		t.Errorf("missing = %v, want [3 6]", m)
	}
	// A lone file stopping on a full-size part keeps its claimed total.
	if m := n.Files[1].Missing(); len(m) != 6 {
		t.Errorf("missing = %v, want parts 4..9", m)
	}
}

func TestAWildlySparseClaimIsStillRejected(t *testing.T) {
	n, err := Parse(nzbDoc(
		nzbFile(`X [1/2] "X.part01.rar" yEnc (1/1000)`, 2, part, part),
		nzbFile(`X [2/2] "X.part02.rar" yEnc (1/3)`, 3, part, 1000),
	))
	if err != nil {
		t.Fatal(err)
	}
	if len(n.Files) != 1 || n.Files[0].Name != "X.part02.rar" || n.Files[0].Index != 0 {
		t.Fatalf("files = %d, want only part02 at index 0", len(n.Files))
	}
}
