package resolver

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/stremio"
)

// An add-on is asked by ID, so a file name that only leaves small words out of
// the title ("casa.flores" for "La casa de las flores") names that title. A
// different title or episode still does not (#2208).
func TestAnAddonAnswerMayLeaveSmallWordsOutOfTheName(t *testing.T) {
	stream := func(file string) string {
		return `{"name":"Addon [1080p]","title":"💾 917 MB\n🔊 AAC\n🗣 Castellano","url":"https://debrid.example/play/x/` + file + `","behaviorHints":{"filename":"` + file + `"}}`
	}
	for _, tc := range []struct {
		name, route, manifest string
		title                 *core.Title
		streams, want         []string
		dropped               []string
	}{
		{
			name: "episode", route: "/stream/series/tt0000001:1:1.json", manifest: "series",
			title: &core.Title{Key: core.EpisodeKey(1, 1, 1), ShowKey: core.ShowKey(1), Type: core.TypeEpisode, Title: "Pilot", ShowTitle: "La casa de las flores",
				ShowEnglishTitle: "The House of Flowers", ShowYear: 2018, Season: 1, Episode: 1, ShowIDs: core.IDs{IMDB: "tt0000001"}},
			streams: []string{"casa.flores.S01E01.1080p.AAC.Spanish.English.mkv", "Casa.de.Flores.S01E01.720p.mkv",
				"casa.sombras.S01E01.1080p.mkv", "casa.S01E01.1080p.mkv", "casa.flores.S01E02.1080p.mkv"},
			want:    []string{"casa.flores.S01E01.1080p.AAC.Spanish.English", "Casa.de.Flores.S01E01.720p"},
			dropped: []string{"otherTitle=2", "otherEpisode=1"},
		},
		{
			name: "film", route: "/stream/movie/tt0000002.json", manifest: "movie",
			title:   &core.Title{Key: core.MovieKey(2), Type: core.TypeMovie, Title: "El secreto de sus ojos", Year: 2009, IDs: core.IDs{IMDB: "tt0000002"}},
			streams: []string{"secreto.sus.ojos.2009.1080p.mkv"},
			want:    []string{"secreto.sus.ojos.2009.1080p"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log bytes.Buffer
			old := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
			t.Cleanup(func() { slog.SetDefault(old) })
			mux := http.NewServeMux()
			mux.HandleFunc("/manifest.json", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"id":"test","resources":["stream"],"types":["` + tc.manifest + `"],"idPrefixes":["tt"]}`))
			})
			mux.HandleFunc(tc.route, func(w http.ResponseWriter, _ *http.Request) {
				var streams []string
				for _, file := range tc.streams {
					streams = append(streams, stream(file))
				}
				_, _ = w.Write([]byte(`{"streams":[` + strings.Join(streams, ",") + `]}`))
			})
			server := httptest.NewServer(mux)
			t.Cleanup(server.Close)
			backend, err := stremio.NewService(server.Client()).Backend(config.Indexer{URL: server.URL + "/manifest.json"})
			if err != nil {
				t.Fatal(err)
			}
			req := searchRequestFor(tc.title)
			releases, err := backend.Search(t.Context(), req, func(context.Context, string) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, rel := range releases {
				got = append(got, rel.Name)
				if reason := rejectIdentity(rel, tc.title, req, "en-US"); reason != "" {
					t.Errorf("%s rejected: %s", rel.Name, reason)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("releases %q, want %q; log: %s", got, tc.want, log.String())
			}
			for _, want := range tc.dropped {
				if !strings.Contains(log.String(), want) {
					t.Errorf("the log does not say %s: %s", want, log.String())
				}
			}
		})
	}
}
