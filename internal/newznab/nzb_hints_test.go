package newznab

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
)

type givenBackend struct {
	fakeBackend
	doc string
}

func (b *givenBackend) FetchNZB(ctx context.Context, _ core.Release, reserve func(context.Context, string) error) ([]byte, error) {
	return []byte(b.doc), reserve(ctx, "grab")
}

// Whoever hands Ether an NZB cannot say in it which file is played.
func TestNZBFromOutsideHasNoHints(t *testing.T) {
	hinted := strings.Replace(playableNZB, "<nzb>", `<nzb><head><meta type="password">secret</meta><meta type="`+nzb.MetaMember+`">{"name":"other.mkv","files":[0]}</meta></head>`, 1)
	ctx := context.Background()
	h := newGrabHouse(t, "sqlite")
	h.serve(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, hinted) })
	site := New(config.Indexer{ID: "site", Name: "Site", URL: "https://site.invalid", Kind: config.IndexerKindCardigann, Definition: "fake", Enabled: true}, nil,
		Options{Backend: func(config.Indexer) (Backend, error) { return &givenBackend{doc: hinted}, nil }})
	for name, get := range map[string]func() ([]byte, error){
		"indexer": func() ([]byte, error) { return h.client(Options{}).FetchNZB(ctx, h.release("a")) },
		"site": func() ([]byte, error) {
			return site.FetchNZB(ctx, core.Release{ID: "r", IndexerID: "site", GUID: "g", Name: "Movie.2020.1080p", NZBURL: "https://site.invalid/nzb/1"})
		},
		"plugin": func() ([]byte, error) { return PreparePluginSearchNZB([]byte(hinted), "") },
	} {
		body, err := get()
		if err != nil {
			t.Fatal(name, err)
		}
		doc, err := nzb.Parse(body)
		if err != nil || len(doc.Files) != 1 || len(doc.Files[0].Segments) != 2 || doc.Password() != "secret" || doc.MetaValue(nzb.MetaMember) != "" {
			t.Errorf("%s: %s, %v", name, body, err)
		}
	}
}
