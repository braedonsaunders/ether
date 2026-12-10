package libraryfilter

import (
	"reflect"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestTagRulesCompileToOwnerTagPredicates(t *testing.T) {
	for _, tc := range []struct {
		op, value string
		want      core.Filter
		wantOp    string
	}{
		{"in", `["Kids"," Family "]`, core.Filter{RequireAnyTags: []string{"kids", "family"}}, "is"},
		{"is", `"kids"`, core.Filter{RequireAnyTags: []string{"kids"}}, "is"},
		{"notIn", `["kids"]`, core.Filter{RequireAnyTags: []string{"kids"}}, "isNot"},
		{"isNot", `"kids"`, core.Filter{RequireAnyTags: []string{"kids"}}, "isNot"},
		{"known", `null`, core.Filter{AnyOwnerTag: true}, "is"},
		{"unknown", `null`, core.Filter{AnyOwnerTag: true}, "isNot"},
	} {
		c, err := compileConditionDepth(textRule(core.RuleFieldTag, tc.op, tc.value), 0, nil, false)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.op, tc.value, err)
		}
		if c.predicate == nil || !reflect.DeepEqual(*c.predicate, tc.want) || c.op != tc.wantOp {
			t.Fatalf("%s %s = %+v op %q, want %+v op %q", tc.op, tc.value, c.predicate, c.op, tc.want, tc.wantOp)
		}
	}
	for _, bad := range []struct{ op, value string }{
		{"gt", `["kids"]`},
		{"in", `[]`},
		{"in", `[" "]`},
		{"in", `["` + strings.Repeat("k", 65) + `"]`},
	} {
		if _, err := compileConditionDepth(textRule(core.RuleFieldTag, bad.op, bad.value), 0, nil, false); err == nil {
			t.Fatalf("accepted tag %s %s", bad.op, bad.value)
		}
	}
	if _, err := compileConditionDepth(textRule(core.RuleFieldTag, "in", `["kids"]`), 0, nil, true); err == nil {
		t.Fatal("plugin library accepted a tag rule")
	}
}

// A Kids library (show only titles tagged kids) binds to the catalogue's
// owner-tag SQL and shows nothing until it is bound.
func TestKidsLibraryTagRuleBindsToCatalogue(t *testing.T) {
	f, err := CompilePolicy([]core.LibraryExclusion{{
		Name: "Kids", Action: "show", MediaType: "mixed", Match: "all",
		Rules: []core.CollectionRule{textRule(core.RuleFieldTag, "in", `["kids"]`)},
	}}, "hide")
	if err != nil {
		t.Fatal(err)
	}
	tagged := &core.Title{Key: core.MovieKey(1), Type: core.TypeMovie}
	untagged := &core.Title{Key: core.MovieKey(2), Type: core.TypeMovie}
	if !f.Hidden(tagged) || !f.Hidden(untagged) {
		t.Fatal("an unbound tag rule must fail closed")
	}
	var compiled []core.Filter
	bound, err := f.BindCatalogue(func(pred core.Filter) (string, []any, error) {
		compiled = append(compiled, pred)
		return "tagged=?", []any{1}, nil
	}, func(_ string, _ []any, title *core.Title) bool {
		return title.Key == tagged.Key
	}, func(core.LibraryID, string) (string, []any, func(*core.Title) bool) { return "", nil, nil })
	if err != nil {
		t.Fatal(err)
	}
	if len(compiled) != 1 || !reflect.DeepEqual(compiled[0].RequireAnyTags, []string{"kids"}) {
		t.Fatalf("compiled predicates = %+v", compiled)
	}
	if bound.Hidden(tagged) || !bound.Hidden(untagged) {
		t.Fatalf("tagged hidden=%v untagged hidden=%v", bound.Hidden(tagged), bound.Hidden(untagged))
	}
	if q, _ := bound.SQLHidden(); !strings.Contains(q, "tagged=?") {
		t.Fatalf("SQLHidden = %q", q)
	}
}
