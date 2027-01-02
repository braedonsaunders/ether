package newznab

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/releaseparse"
)

func TestRussianSeriesAttributes(t *testing.T) {
	const feed = `<rss xmlns:torznab="http://torznab.com/schemas/2015/feed"><channel>
<item>
      <title>Черный Плаш / Darkwing Duck / Сезон: 1-3 / 20 серий (Tad Stones / Тэд Стоунс) [1991, США, Приключения, SATRip] Dub</title>
      <torznab:attr name="site" value="rutracker"/>
      <torznab:attr name="language" value="rus"/>
      <torznab:attr name="year" value="1991"/>
    </item>
<item><title>Блуи / Bluey / Серии: 1-52 из 52</title>
<torznab:attr name="season" value="1"/><torznab:attr name="year" value="2018"/></item>
<item><title>Блуи / Bluey / Сезон: 2 [2020, Австралия, WEB-DL]</title>
<torznab:attr name="season" value="1"/><torznab:attr name="year" value="2018"/></item>
</channel></rss>`
	rows, err := parseFeed([]byte(feed), "test")
	if err != nil || len(rows) != 3 {
		t.Fatalf("feed: %d rows, %v", len(rows), err)
	}
	for i, row := range rows {
		if len(row.Info.Seasons) != []int{3, 1, 1}[i] || row.Info.Seasons[0] != []int{1, 1, 2}[i] {
			t.Errorf("item %d seasons %v", i, row.Info.Seasons)
		}
		if got := releaseparse.EpisodeSeriesYearFor(&row, []int{1991, 2018, 2018}[i]); got != []int{1991, 2018, 0}[i] {
			t.Errorf("item %d year %d", i, got)
		}
	}
}
