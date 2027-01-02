package plex

import (
	"encoding/xml"
	"net/http"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

func TestHideUnwatchedEpisodeCounts(t *testing.T) {
	f := newFixture(func(d *testServerDeps) {
		base := d.Host.HostConfig
		setDepsConfig(d, func() config.Config {
			cfg := base()
			cfg.Plex.ShowUnwatchedEpisodeCounts = new(false)
			return cfg
		})
	})
	defer f.srv.Close()

	f.state.set(ownerUser.ID, ws(bbE1.Key, 0, 1))
	target := "/library/metadata/" + breakingBad.Key.String()
	check := func(product string, wantTotal string, wantViewed int) {
		t.Helper()
		res := f.get(t, target, "X-Plex-Product", product)
		if res.Code != http.StatusOK {
			t.Fatalf("detail status %d: %s", res.Code, res.Body)
		}
		var detail struct {
			Show struct {
				Total  string `xml:"leafCount,attr"`
				Viewed int    `xml:"viewedLeafCount,attr"`
			} `xml:"Directory"`
		}
		if err := xml.Unmarshal(res.Body.Bytes(), &detail); err != nil {
			t.Fatal(err)
		}
		if detail.Show.Total != wantTotal || detail.Show.Viewed != wantViewed {
			t.Fatalf("%s: got leafCount=%q, viewedLeafCount=%d, want %q and %d",
				product, detail.Show.Total, detail.Show.Viewed, wantTotal, wantViewed)
		}
	}

	check("Plex for Apple TV", "", 1)
	check("Plex Web", "2", 1)
	f.state.set(ownerUser.ID, ws(bbE2.Key, 0, 1))
	check("Plex for Apple TV", "2", 2)
}

// Plex for Apple TV draws 0 watched of 0 as watched. Web and desktop keep the
// total for Mark as Watched.
func TestZeroEpisodeTotalSendsNoCounts(t *testing.T) {
	row := func(key, kind string, total int) model.Metadata {
		return model.Metadata{RatingKey: key, Type: kind, LeafCount: model.Ptr(total), ViewedLeafCount: model.Ptr(0)}
	}
	unknown := row("1", "show", 0)
	mc := &model.MediaContainer{
		Metadata:     []model.Metadata{row("2", "show", 3), {Type: "movie", Children: &model.Children{Metadata: []model.Metadata{row("3", "season", 0)}}}},
		Hub:          []model.Hub{{Metadata: []model.Metadata{unknown}}},
		SearchResult: []model.SearchResult{{Metadata: &unknown}},
	}
	for product, zeros := range map[string]int{"Plex for Apple TV": 0, "Plex Web": 3} {
		for _, hidden := range []bool{false, true} {
			got, err := marshalResponse(mc, &Request{Product: product, Format: model.XML, hideUnwatchedEpisodeCounts: hidden}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			body := string(got)
			if n := strings.Count(body, `leafCount="0"`); n != zeros && !hidden {
				t.Errorf("%s: %d zero totals, want %d: %s", product, n, zeros, body)
			}
			if n := strings.Count(body, `viewedLeafCount="0"`); n != zeros+1 {
				t.Errorf("%s hidden=%t: %d viewed counts, want %d: %s", product, hidden, n, zeros+1, body)
			}
		}
	}
	if unknown.LeafCount == nil || mc.Metadata[1].Children.Metadata[0].LeafCount == nil {
		t.Error("the response changed the rows it was built from")
	}
}
