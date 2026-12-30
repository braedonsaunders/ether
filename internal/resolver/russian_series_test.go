package resolver

import (
	"os"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

func TestRussianSeriesPacks(t *testing.T) {
	data, err := os.ReadFile("../releaseparse/testdata/russian_series.txt")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		t.Run(name, func(t *testing.T) {
			show, year, season := "Darkwing Duck", 1991, 2
			if strings.Contains(name, "Bluey") {
				show, year, season = "Bluey", 2018, 1
			}
			title := &core.Title{Type: core.TypeEpisode, ShowTitle: show, ShowYear: year, Season: season, Episode: 5, Title: "The Mystery"}
			r := core.Release{ID: "pack", Name: name, Info: releaseparse.Parse(name), Protocol: core.ProtocolTorrent}
			req := core.SearchRequest{Type: core.TypeEpisode, Title: show, Year: year, Season: season, Episode: 5, EpisodeTitle: title.Title}
			reason := rejectIdentity(r, title, req, "")
			if proof := (localIdentity{}).proofAfterCheck(r, title, req, reason); reason != "" || proof != proofYear {
				t.Errorf("reason=%q proof=%v title=%q seasons=%v year=%d", reason, proof, r.Info.Title, r.Info.Seasons, r.Info.Year)
			}
			if target := withTarget(r, req).Target; target == nil || target.Season != season || target.Episode != 5 {
				t.Error("missing episode target")
			}
		})
	}
}

func TestRussianPackFileSelection(t *testing.T) {
	name := "Черный Плаш / Darkwing Duck / Сезон: 1-3 / Серии: 0-91 из 91 [1991-1992, США, DVDRemux]"
	rel := core.Release{ID: "pack", Name: name, Info: releaseparse.Parse(name), Protocol: core.ProtocolTorrent}
	for _, tc := range []struct {
		label    string
		absolute int
		files    []string
		want     string
	}{
		{"folder", 70, []string{"Show - 05.mkv", "Season 2/Show - 05.mkv"}, "Season 2/Show - 05.mkv"},
		{"conflict", 70, []string{"S02E05 (071).mkv", "S02E05 (070).mkv"}, "S02E05 (070).mkv"},
		{"shows", 0, []string{"Other.S02E05.mkv", "Darkwing.Duck.S02E05.mkv"}, "Darkwing.Duck.S02E05.mkv"},
		{"season", 0, []string{"S01E05.mkv", "S02E05.mkv"}, "S02E05.mkv"},
		{"absolute", 70, []string{"05. Начало.mkv", "70. Конец.mkv"}, "70. Конец.mkv"},
		{"unknown", 0, []string{"05. Начало.mkv", "70. Конец.mkv"}, ""},
		{"unmarked", 0, []string{"video.mkv"}, ""},
	} {
		t.Run(tc.label, func(t *testing.T) {
			req := core.SearchRequest{Type: core.TypeEpisode, Title: "Darkwing Duck", Year: 1991, EpisodeTitle: "The Mystery", Season: 2, Episode: 5, AbsoluteEpisode: tc.absolute}
			target := withTarget(rel, req).Target
			if target == nil {
				t.Fatal("missing pack target")
			}
			var files []debrid.File
			for _, path := range tc.files {
				files = append(files, debrid.File{Path: path, Size: int64(400-len(files)) << 20})
			}
			f, err := debrid.ChooseFile(files, target)
			if f.Path != tc.want || (err != nil) != (tc.want == "") {
				t.Fatalf("got %q, %v, want %q", f.Path, err, tc.want)
			}
		})
	}
}

func TestRussianPackNZB(t *testing.T) {
	name := "Черный Плаш / Darkwing Duck / Сезон: 1-3 / Серии: 0-91 из 91"
	r := core.Release{ID: "pack", Name: name, Info: releaseparse.Parse(name), Protocol: core.ProtocolUsenet}
	req := core.SearchRequest{Type: core.TypeEpisode, Season: 2, Episode: 5, AbsoluteEpisode: 70}
	data := []byte(`<nzb>
<file poster="p" date="1" subject="&quot;05. Начало.mkv&quot; yEnc (1/1)"><groups><group>a.b</group></groups><segments><segment bytes="100" number="1">a@x</segment></segments></file>
<file poster="p" date="1" subject="&quot;70. Конец.mkv&quot; yEnc (1/1)"><groups><group>a.b</group></groups><segments><segment bytes="100" number="1">b@x</segment></segments></file>
</nzb>`)
	got, err := debrid.PackEpisodeNZB(data, withTarget(r, req))
	if err != nil || strings.Contains(string(got), "a@x") || !strings.Contains(string(got), "b@x") {
		t.Fatalf("wrong file: %s, %v", got, err)
	}
}
