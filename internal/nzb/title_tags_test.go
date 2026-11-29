package nzb

import (
	"fmt"
	"strings"
	"testing"
)

func TestResolveTitleTagsUsesSizeAgainstMainVideo(t *testing.T) {
	const gb = int64(1) << 30
	for _, tc := range []struct {
		name   string
		names  []string
		sizes  []int64
		sample []bool
		extra  []bool
	}{
		{
			name:   "leading Sample next to the feature",
			names:  []string{"Movie.2024.1080p.mkv", "Sample.Movie.2024.1080p.mkv"},
			sizes:  []int64{8 * gb, 60 << 20},
			sample: []bool{false, true},
			extra:  []bool{false, false},
		},
		{
			name:   "leading Bonus next to the feature",
			names:  []string{"Movie.2024.1080p.mkv", "Bonus.Movie.2024.Disc.mkv"},
			sizes:  []int64{8 * gb, gb},
			sample: []bool{false, false},
			extra:  []bool{false, true},
		},
		{
			name:   "a lone title word is the feature",
			names:  []string{"Proof.2005.1080p.mkv"},
			sizes:  []int64{8 * gb},
			sample: []bool{false},
			extra:  []bool{false},
		},
		{
			name:   "a title word on a file as large as the main one",
			names:  []string{"Movie.2024.mkv", "Proof.2005.mkv"},
			sizes:  []int64{8 * gb, 7 * gb},
			sample: []bool{false, false},
			extra:  []bool{false, false},
		},
		{
			name:   "an episode pack whose titles all start with an extras word",
			names:  []string{"Extras.S01E01.mkv", "Extras.S01E02.mkv"},
			sizes:  []int64{gb, 3 * gb},
			sample: []bool{false, false},
			extra:  []bool{false, false},
		},
		{
			name:   "a Sample folder needs no size",
			names:  []string{"Movie.2024.mkv", "Sample/Movie.2024.mkv"},
			sizes:  []int64{8 * gb, 7 * gb},
			sample: []bool{false, true},
			extra:  []bool{false, false},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			infos := ClassifySized(tc.names, tc.sizes)
			for i, in := range infos {
				if in.Sample != tc.sample[i] || in.Extra != tc.extra[i] {
					t.Errorf("%s: sample=%v extra=%v, want sample=%v extra=%v", tc.names[i], in.Sample, in.Extra, tc.sample[i], tc.extra[i])
				}
			}
		})
	}
}

func TestParseResolvesTitleTagsAcrossFiles(t *testing.T) {
	file := func(name string, bytes int) string {
		return fmt.Sprintf(`<file subject="&quot;%s&quot; yEnc (1/1)"><groups><group>g</group></groups><segments><segment bytes="%d" number="1">%s@x</segment></segments></file>`, name, bytes, name)
	}
	doc := `<nzb>` + file("Sample.Movie.2024.mkv", 1000) + file("Movie.2024.mkv", 100000) + `</nzb>`
	n, err := Parse([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]*File{}
	for _, f := range n.Files {
		byName[strings.ToLower(f.Name)] = f
	}
	if !byName["sample.movie.2024.mkv"].Info.Sample {
		t.Error("Sample.Movie.2024.mkv next to the feature should be a sample")
	}
	if byName["movie.2024.mkv"].Info.Sample {
		t.Error("Movie.2024.mkv must stay the feature")
	}
	lone, err := Parse([]byte(`<nzb>` + file("Proof.2005.mkv", 1000) + `</nzb>`))
	if err != nil {
		t.Fatal(err)
	}
	if lone.Files[0].Info.Sample {
		t.Error("a lone Proof.2005.mkv is the feature, not a sample")
	}
}
