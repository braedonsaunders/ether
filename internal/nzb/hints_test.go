package nzb

import (
	"fmt"
	"strings"
	"testing"
)

// A downloaded document cannot choose which file is played, however it writes that.
func TestWithoutHints(t *testing.T) {
	doc := func(head, tail string) []byte {
		return []byte(fmt.Sprintf(`<nzb>%s<file subject="&quot;a.mkv&quot; yEnc (1/1)" poster="P" date="1700000000"><groups><group>g</group></groups><segments><segment bytes="5" number="1">a@x</segment></segments></file>%s</nzb>`, head, tail))
	}
	for _, plain := range []string{"", `<head><meta type="title">Ether-Film &#33;</meta><meta type="password">secret</meta></head>`} {
		if in := doc(plain, ""); string(WithoutHints(in)) != string(in) {
			t.Errorf("%q was written anew", plain)
		}
	}
	// What says nothing of a <meta> does not have a large document read for it.
	if mayHint([]byte(strings.Replace(string(doc(`<head><meta type="title">a</meta></head>`, "")), "a@x", "ether-&#45;@x", 1))) {
		t.Error("goes by an article")
	}
	for _, typ := range []string{`meta type="ether-member"`, `meta type="ether-episode"`, `META type="Ether-Member"`, `meta type=" ether-nonvideo"`, `meta type="&#101;ther-movie"`, `meta type="ether&#x2d;movie"`,
		`meta x=">" type="ether-member"`, `x:meta type="ether-member"`, "meta\n type='ether-subject-names'"} {
		name, _, _ := strings.Cut(strings.ReplaceAll(typ, "\n", " "), " ")
		meta := `<head><meta type="password">secret</meta><` + typ + `>{}</` + name + `></head>`
		for _, in := range [][]byte{doc(meta, ""), doc("", meta)} {
			got, err := Parse(WithoutHints(in))
			if err != nil || len(got.Files) != 1 || got.Files[0].Name != "a.mkv" || got.Files[0].Segments[0].MessageID != "a@x" || got.Password() != "secret" {
				t.Fatalf("%q: %+v, %v", typ, got, err)
			}
			for k := range got.Meta {
				if k != "password" {
					t.Errorf("%q left %q", typ, k)
				}
			}
		}
	}
}

// The name of the file to play is read from the head of a document as Parse reads it.
func TestMemberName(t *testing.T) {
	const name = `A "B" & <C>/d'e.mkv`
	doc, err := Parse([]byte(`<nzb><file subject="&quot;a.mkv&quot; yEnc (1/1)" poster="P" date="1700000000"><groups><group>g</group></groups><segments><segment bytes="5" number="1">a@x</segment></segments></file></nzb>`))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"", name} {
		extra := map[string]string{}
		if want != "" {
			extra[MetaMember] = MemberHint{Name: want, Files: []int{0}}.String()
		}
		data, _ := doc.SubsetMeta(func(*File) bool { return true }, extra)
		if got := MemberName(data); got != want {
			t.Errorf("%q, want %q", got, want)
		}
		again, err := Parse(data)
		if err != nil {
			t.Fatal(err)
		}
		if h, _ := again.MemberHint(); h.Name != want {
			t.Errorf("Parse: %q, want %q", h.Name, want)
		}
	}
	for _, other := range []string{"", "ETHER-LOCAL/1\n{}", `<meta type="ether-member">`, `<nzb><head><meta type="ether-member">{"name":</meta></head>`} {
		if got := MemberName([]byte(other)); got != "" {
			t.Errorf("%q has %q", other, got)
		}
	}
}
