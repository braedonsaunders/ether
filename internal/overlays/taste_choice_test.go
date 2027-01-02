package overlays

import "testing"

func TestTasteDecidesOnlyBetweenTaggedImages(t *testing.T) {
	plain, tagged := Variant{Path: "/a.jpg"}, Variant{Path: "/b.jpg", Tags: []string{"drama"}}
	for _, tc := range []struct {
		name     string
		variants []Variant
		pinned   string
		want     bool
	}{
		{"nothing saved", nil, "", false},
		{"one image", []Variant{tagged}, "", false},
		{"no tags", []Variant{plain, plain}, "", false},
		{"pinned", []Variant{plain, tagged}, "/a.jpg", false},
		{"tagged choice", []Variant{plain, tagged}, "", true},
	} {
		if got := tasteDecides(tc.variants, tc.pinned); got != tc.want {
			t.Errorf("%s: %v", tc.name, got)
		}
	}
}
