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
