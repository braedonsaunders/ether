package resolver

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

const memoFormats = `[
{"name":"Atmos","trash_scores":{"default":500},"specifications":[{"implementation":"ReleaseTitleSpecification","fields":{"value":"atmos"}}]},
{"name":"Grp","specifications":[{"implementation":"ReleaseGroupSpecification","fields":{"value":"^GRP"}}]},
{"name":"Ed","specifications":[{"implementation":"EditionSpecification","fields":{"value":"director"}}]},
{"name":"1080","specifications":[{"implementation":"ResolutionSpecification","fields":{"value":1080}}]},
{"name":"Web","specifications":[{"implementation":"SourceSpecification","fields":{"value":7}}]},
{"name":"Big","specifications":[{"implementation":"SizeSpecification","fields":{"min":10,"max":0}}]},
{"name":"Orig","specifications":[{"implementation":"LanguageSpecification","fields":{"value":-2}}]},
{"name":"Jpn","specifications":[{"implementation":"LanguageSpecification","fields":{"value":8}}]},
{"name":"SonarrTitle","app":"sonarr","specifications":[{"implementation":"ReleaseTitleSpecification","fields":{"value":"\\\\.mkv$"}}]},
{"name":"RadarrTitle","app":"radarr","specifications":[{"implementation":"ReleaseTitleSpecification","fields":{"value":"A\\\\.Movie"}}]}
]`

func memoReleases() []core.Release {
	var out []core.Release
	srcs := []core.Source{core.SourceWEBDL, core.SourceBluRay, core.SourceRemux, core.SourceHDTV}
	langs := [][]string{nil, {"english"}, {"japanese"}, {"english", "japanese"}}
	for i := 0; i < 300; i++ {
		r := core.Release{Name: fmt.Sprintf("Some.Movie.2020.%d.1080p.Atmos-GRP%d.mkv", i%7, i%3), Size: int64(i%5) << 33}
		if i%4 == 0 {
			r.Name = fmt.Sprintf("Some Movie %d WEB", i)
		}
		r.Info.Title = "Some Movie"
		r.Info.Group = fmt.Sprintf("GRP%d", i%3)
		r.Info.Edition = []string{"", "Directors Cut"}[i%2]
		r.Info.Height = []int{720, 1080, 2160}[i%3]
		r.Info.Source = srcs[i%len(srcs)]
		r.Info.Languages = langs[i%len(langs)]
		out = append(out, r)
	}
	return out
}

func memoScorer(t testing.TB) *FormatScorer {
	defs, err := ImportCustomFormats([]byte(memoFormats))
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewFormatScorer(defs)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// reference scores without the memo.
func (s *FormatScorer) scoreUncached(r core.Release, scores map[string]int, original string) (int, []FormatMatch, error) {
	idx, err := s.matchFormats(r, original)
	if err != nil {
		return 0, nil, err
	}
	return s.applyScores(idx, scores)
}

func TestFormatMemoMatchesUncached(t *testing.T) {
	s := memoScorer(t)
	profiles := []map[string]int{nil, {"Atmos": 500, "Grp": -20}, {"Web": 7, "Orig": 3, "Jpn": 9, "Big": 100}}
	for pass := 0; pass < 2; pass++ { // second pass is served from the memo
		for _, r := range memoReleases() {
			for _, original := range []string{"", "japanese", "english"} {
				for _, sc := range profiles {
					gt, gm, ge := s.scoreFormats(r, sc, original)
					wt, wm, we := s.scoreUncached(r, sc, original)
					if gt != wt || !reflect.DeepEqual(gm, wm) || (ge == nil) != (we == nil) {
						t.Fatalf("%q original %q: memo %d %v, direct %d %v", r.Name, original, gt, gm, wt, wm)
					}
				}
			}
		}
	}
	if len(s.memo.m) == 0 {
		t.Fatal("memo unused")
	}
}

func TestFormatMemoKeyDistinguishesInputs(t *testing.T) {
	base := core.Release{Name: "n", Size: 5}
	base.Info.Languages = []string{"a"}
	seen := map[string]string{formatMemoKey(base, ""): "base"}
	vary := map[string]func(r *core.Release) string{
		"name":    func(r *core.Release) string { r.Name = "m"; return "" },
		"title":   func(r *core.Release) string { r.Info.Title = "t"; return "" },
		"group":   func(r *core.Release) string { r.Info.Group = "g"; return "" },
		"edition": func(r *core.Release) string { r.Info.Edition = "e"; return "" },
		"height":  func(r *core.Release) string { r.Info.Height = 1; return "" },
		"source":  func(r *core.Release) string { r.Info.Source = core.SourceWEBDL; return "" },
		"size":    func(r *core.Release) string { r.Size = 6; return "" },
		"langs":   func(r *core.Release) string { r.Info.Languages = []string{"a", "b"}; return "" },
		"lang2":   func(r *core.Release) string { r.Info.Languages = []string{"ab"}; return "" },
	}
	for n, f := range vary {
		r := base
		f(&r)
		k := formatMemoKey(r, "")
		if p, dup := seen[k]; dup {
			t.Fatalf("%s collides with %s", n, p)
		}
		seen[k] = n
	}
	if _, dup := seen[formatMemoKey(base, "x")]; dup {
		t.Fatal("original not in key")
	}
}

func TestFormatMemoInvalidatedByNewScorer(t *testing.T) {
	r := core.Release{Name: "Movie.Atmos"}
	s1, _ := NewFormatScorer([]core.CustomFormat{{ID: "a", Name: "a", Specifications: []core.FormatSpecification{{Implementation: "ReleaseTitleSpecification", Fields: map[string]json.RawMessage{"value": json.RawMessage(`"atmos"`)}}}}})
	if sc, _, _ := s1.scoreFormats(r, map[string]int{"a": 5}, ""); sc != 5 {
		t.Fatalf("score %d", sc)
	}
	s2, _ := NewFormatScorer([]core.CustomFormat{{ID: "a", Name: "a", Specifications: []core.FormatSpecification{{Implementation: "ReleaseTitleSpecification", Fields: map[string]json.RawMessage{"value": json.RawMessage(`"dts"`)}}}}})
	if sc, m, _ := s2.scoreFormats(r, map[string]int{"a": 5}, ""); sc != 0 || len(m) != 0 {
		t.Fatalf("stale memo after config change: %d %v", sc, m)
	}
}

func TestFormatMemoBoundedAndErrorsNotCached(t *testing.T) {
	var m formatMemo
	for i := 0; i < maxFormatMemo*2+5; i++ {
		m.put(fmt.Sprint(i), nil)
		if len(m.m) > maxFormatMemo {
			t.Fatal("memo exceeds bound")
		}
	}
	// matchFormats errors return before put; scoreFormats only stores on success.
	s := memoScorer(t)
	s.formats[0].specs[0].re.MatchTimeout = 1 // 1ns: certain timeout on a long name
	long := core.Release{Name: string(make([]byte, 0)) + fmt.Sprintf("%0200000d", 7)}
	if _, _, err := s.scoreFormats(long, nil, ""); err == nil {
		t.Skip("regex did not time out on this machine")
	}
	if len(s.memo.m) != 0 {
		t.Fatal("error result cached")
	}
}

func TestFormatMemoConcurrent(t *testing.T) {
	s := memoScorer(t)
	rels := memoReleases()
	sc := map[string]int{"Atmos": 500}
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for _, r := range rels {
				gt, gm, e1 := s.scoreFormats(r, sc, "english")
				wt, wm, e2 := s.scoreUncached(r, sc, "english")
				if e1 != nil || e2 != nil {
					continue // regex time budget exceeded under -race load
				}
				if gt != wt || !reflect.DeepEqual(gm, wm) {
					t.Errorf("mismatch %q", r.Name)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func benchScore(b *testing.B, cached bool) {
	s := memoScorer(b)
	var rels []core.Release
	for len(rels) < 1400 {
		rels = append(rels, memoReleases()...)
	}
	for i := range rels {
		rels[i].Name = fmt.Sprintf("%s.%d", rels[i].Name, i)
	}
	rels = rels[:1400]
	sc := map[string]int{"Atmos": 500}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for _, r := range rels {
			if cached {
				s.scoreFormats(r, sc, "english")
			} else {
				s.scoreUncached(r, sc, "english")
			}
		}
	}
}

func BenchmarkScore1400Uncached(b *testing.B) { benchScore(b, false) }
func BenchmarkScore1400Memoized(b *testing.B) { benchScore(b, true) }
