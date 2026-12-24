package core

import (
	"bytes"
	"encoding/gob"
	"encoding/json"
	"strings"
	"testing"
)

// A search is remembered by its encoded request, with who may serve it.
func TestSourcePolicyIsPartOfAnEncodedRequest(t *testing.T) {
	seen := map[string]string{}
	for _, p := range []*SourcePolicy{
		nil,
		NewSourcePolicy(nil, "", &ReleaseSources{From: SourcesDebrid}),
		NewSourcePolicy(nil, "", &ReleaseSources{Indexers: []string{"a"}}),
	} {
		var b bytes.Buffer
		if err := gob.NewEncoder(&b).Encode(SearchRequest{Title: "Film", Sources: p}); err != nil {
			t.Fatalf("%q: %v", p.Key(), err)
		}
		encoded := b.String()
		var read SearchRequest
		if err := gob.NewDecoder(&b).Decode(&read); err != nil || read.Sources.Key() != p.Key() || p != nil && read.Sources.MayServe(IndexerSource{ID: "a"}) {
			t.Errorf("%q is read as %+v, %v", p.Key(), read.Sources, err)
		}
		if other, ok := seen[encoded]; ok {
			t.Errorf("%q is encoded like %q", p.Key(), other)
		}
		seen[encoded] = p.Key()
	}
}

// A profile that leaves nothing out is the one it was before it could, whatever is
// written; what it leaves out makes another one of it.
func TestSelectionKeyKnowsSources(t *testing.T) {
	key := func(s *ReleaseSources) string { return QualityProfile{Name: "4K", Sources: s}.ComputeSelectionKey() }
	if none := key(nil); key(&ReleaseSources{}) != none || key(&ReleaseSources{Indexers: []string{}}) != none ||
		key(&ReleaseSources{From: SourcesUsenet}) == none || key(&ReleaseSources{Indexers: []string{"a"}}) == none {
		t.Error("the key does not go by what is left out")
	}
	if raw, err := json.Marshal(QualityProfile{Name: "4K"}); err != nil || strings.Contains(string(raw), "sources") {
		t.Errorf("a profile without sources is written as %s, %v", raw, err)
	}
}
