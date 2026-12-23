package vault

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/nzb"
)

func sumRecord() *Record {
	file := func(ids ...string) *nzb.File {
		f := &nzb.File{Name: "v"}
		for i, id := range ids {
			f.Segments = append(f.Segments, nzb.Segment{Number: i + 1, Bytes: 100, MessageID: id})
		}
		return f
	}
	return &Record{Kind: KindUsenet, NZB: &nzb.NZB{Files: []*nzb.File{file("a1", "a2"), file("b1", "b2"), file("c1")}}, Layout: &Layout{Container: "rar",
		Members: []Member{{Name: "one", Size: 10, Stored: true, Extents: []Extent{{File: 0, Offset: 5, Size: 6}, {File: 1, Size: 4}}}, {Name: "two", Size: 3, Extents: []Extent{{File: 2, Size: 3}}}},
		Volumes: []VolumeLayout{{File: 0, Size: 100}}}}
}

// The checksum is that of the file's bytes: what a play learns later about the
// same bytes leaves it, whatever changes them does not.
func TestFileSum(t *testing.T) {
	at, was, ok := FileSum(sumRecord(), "one")
	if at != 0 || !ok || was == 0 {
		t.Fatal(at, was, ok)
	}
	for _, tc := range []struct {
		name   string
		change func(*Record)
		same   bool
	}{
		{"an episode number", func(r *Record) { r.Layout.Members[0].Season, r.Layout.Members[0].Episode = 1, 2 }, true},
		{"the start of the file", func(r *Record) { r.Layout.Members[0].PrefixHash = "x" }, true},
		{"a volume seen whole", func(r *Record) { r.Layout.Volumes[0].Verified, r.Layout.Volumes[0].HeadSize = true, 7 }, true},
		{"a volume's size", func(r *Record) { r.Layout.Volumes[0].Size = 101 }, true},
		{"kept first articles", func(r *Record) { r.Layout.FirstArticles = map[int][]byte{0: {1}} }, true},
		{"a password", func(r *Record) { r.Password, r.NZB.Meta = "p", map[string][]string{"password": {"p"}} }, true},
		{"the posting's name", func(r *Record) { r.Name = "other" }, true},
		{"a volume's name", func(r *Record) { r.NZB.Files[0].Name = "clear" }, true},
		{"another file", func(r *Record) { r.Layout.Members[1].Size = 4 }, true},
		{"another file's articles", func(r *Record) { r.NZB.Files[2].Segments[0].MessageID = "z" }, true},
		{"another place in the list", func(r *Record) { m := r.Layout.Members; m[0], m[1] = m[1], m[0] }, true},
		{"its size", func(r *Record) { r.Layout.Members[0].Size = 11 }, false},
		{"where its bytes are", func(r *Record) { r.Layout.Members[0].Extents[0].Offset = 6 }, false},
		{"in which volume", func(r *Record) { r.Layout.Members[0].Extents[1].File = 2 }, false},
		{"how it is stored", func(r *Record) { r.Layout.Members[0].Stored = false }, false},
		{"an article of its volumes", func(r *Record) { r.NZB.Files[1].Segments[1].MessageID = "z" }, false},
		{"the order of its volumes' articles", func(r *Record) { s := r.NZB.Files[0].Segments; s[0].MessageID, s[1].MessageID = "a2", "a1" }, false},
	} {
		r := sumRecord()
		tc.change(r)
		if _, sum, ok := FileSum(r, "one"); !ok || (sum == was) != tc.same {
			t.Errorf("%s: same %v, want %v", tc.name, sum == was, tc.same)
		}
	}
	for name, change := range map[string]func(*Record){
		"no layout":      func(r *Record) { r.Layout = nil },
		"no posting":     func(r *Record) { r.NZB = nil },
		"not named":      func(r *Record) { r.Layout.Members[0].Name = "x" },
		"named twice":    func(r *Record) { r.Layout.Members[1].Name = "one" },
		"no such volume": func(r *Record) { r.Layout.Members[0].Extents[0].File = 9 },
	} {
		r := sumRecord()
		change(r)
		if _, _, ok := FileSum(r, "one"); ok {
			t.Error(name)
		}
	}
}

// A layout that leaves a needed file out gets it back with its volumes; what
// it says itself stays, and layouts of different kinds are not mixed.
func TestLayoutKeepsNeededFiles(t *testing.T) {
	old := sumRecord().Layout
	l := Layout{Container: "rar", Members: []Member{old.Members[1]}, Volumes: []VolumeLayout{{File: 1, Size: 5}}}
	l.keep(old, []string{"one", "two", "unknown"})
	if len(l.Members) != 2 || l.Members[1].Name != "one" || len(l.Members[1].Extents) != 2 || len(l.Volumes) != 2 || l.Volumes[1].File != 0 {
		t.Fatalf("%+v", l)
	}
	other := Layout{Container: "raw"}
	other.keep(old, []string{"one"})
	(&Layout{}).keep(nil, []string{"one"})
	if len(other.Members) != 0 {
		t.Fatalf("%+v", other)
	}
}
