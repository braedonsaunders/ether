package posterink

import (
	"reflect"
	"testing"
)

func TestInfoSegmentsRespectsFieldAndMarkOrder(t *testing.T) {
	fields := Fields{Genre: " Drama ", Year: 2025, Score: "8.6"}
	order := []FieldPart{
		{Field: Year},
		{Field: Genre, Before: []SegmentKind{Bullet}},
		{Field: Score, Before: []SegmentKind{Pip, Star}},
	}
	want := []Segment{{Text: "2025", Field: Year}, {Kind: Bullet}, {Text: "Drama"}, {Kind: Pip}, {Kind: Star}, {Text: "8.6", Field: Score}}
	if got := InfoSegments(fields, order, false); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
	want = []Segment{{Kind: Star}, {Text: "8.6", Field: Score}}
	if got := InfoSegments(Fields{Score: "8.6"}, order, true); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}
