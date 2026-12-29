package stremiolinks

import (
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
)

func TestLinksNameCastAndStudio(t *testing.T) {
	title := frontend.Title{Genres: []string{"Drama"}}
	if links := For("movie", title); links != nil {
		t.Fatalf("genres alone made links: %v", links)
	}
	title.Cast = []frontend.Person{{Name: "Ann Lee"}, {Name: "Ann Lee"}, {Name: ""}}
	title.Studios = []string{"North & Co"}
	got := map[string]string{}
	links := For("movie", title)
	for _, link := range links {
		got[link["category"]+":"+link["name"]] = link["url"]
	}
	if len(links) != 3 || got["Cast:Ann Lee"] != "stremio:///search?search=Ann%20Lee" ||
		got["Studios:North & Co"] == "" || !strings.HasSuffix(got["Genres:Drama"], "/movie/top?genre=Drama") {
		t.Fatalf("links %v", links)
	}
}
