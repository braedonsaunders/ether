package stream

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/archive"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

func TestThroughNumberedArchive(t *testing.T) {
	doc := nzb.NZB{Meta: map[string][]string{nzb.MetaEpisode: {"2:5:70,through"}}}
	h, ok := doc.EpisodeHint()
	if !ok || memberMatchesHint(h, "05. Начало.mkv") || !memberMatchesHint(h, "70. Конец.mkv") || !memberMatchesHint(h, "S02E05.mkv") {
		t.Fatalf("wrong episode in archive for %v", h)
	}
}

func TestRussianPackArchiveSelection(t *testing.T) {
	const name = "Сериал Сезон 1-3 Серии 1-91 из 91"
	r := core.Release{Name: name, Info: releaseparse.Parse(name), Target: &core.ReleaseTarget{
		Season: 2, Episode: 5, AbsoluteEpisode: 70, ThroughNumbered: true,
	}}
	for _, outer := range []string{"70. Конец.rar", name + ".rar"} {
		t.Run(outer, func(t *testing.T) {
			data := []byte(`<nzb><file poster="p" date="1" subject="&quot;` + outer + `&quot; yEnc (1/1)"><groups><group>a.b</group></groups><segments><segment bytes="100" number="1">a@x</segment></segments></file></nzb>`)
			out, err := debrid.PackEpisodeNZB(data, r)
			if err != nil {
				t.Fatal(err)
			}
			doc, err := nzb.ParseMedia(out)
			if err != nil {
				t.Fatal(err)
			}
			b := &builder{rel: &release{doc: doc}}
			members := []archive.Member{{Name: "S02E06.mkv", Size: 500 << 20}, {Name: "S02E05.mkv", Size: 400 << 20}}
			if got := b.chooseMember(members); got == nil || got.Name != "S02E05.mkv" {
				t.Fatalf("wrong member: %+v", got)
			}
			if got := b.chooseMember(members[:1]); got != nil {
				t.Errorf("played a different episode: %s", got.Name)
			}
		})
	}
}
