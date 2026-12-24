package collections

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

// arrServer answers each path (with its query) with one body.
func arrServer(t *testing.T, kind string, answers map[string]string) (row config.ArrIntegration, asked *[]string) {
	t.Helper()
	asked = new([]string)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		at := strings.TrimPrefix(r.URL.RequestURI(), "/api/v3/")
		*asked = append(*asked, at)
		body, ok := answers[at]
		if !ok || r.Method != http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = fmt.Fprint(w, body)
	}))
	t.Cleanup(s.Close)
	return config.ArrIntegration{Kind: kind, URL: s.URL, APIKey: "key"}, asked
}

const (
	arrHash = "ABCDEF0123456789ABCDEF0123456789ABCDEF01"
	arrUUID = "0b1f4c0e-6d0a-4f0e-9d8f-0a1b2c3d4e5f"
)

func historyPath(page int) string {
	return fmt.Sprintf("history?page=%d&pageSize=1000&sortKey=date&sortDirection=descending&eventType=3", page)
}

// historyPage is a page of the history as both servers write it.
func historyPage(page, total int, records ...string) string {
	return fmt.Sprintf(`{"page":%d,"pageSize":1000,"sortKey":"date","sortDirection":"descending","totalRecords":%d,"records":[%s]}`, page, total, strings.Join(records, ","))
}

func historyRecord(file, download, name string) string {
	id := ""
	if download != "" {
		id = fmt.Sprintf(`"downloadId":%q,`, download)
	}
	return fmt.Sprintf(`{"id":1,"movieId":7,"eventType":"downloadFolderImported","date":"2026-01-02T10:00:00Z",%s"sourceTitle":%q,
 "data":{"fileId":%q,"droppedPath":"/downloads/%s/film.mkv","importedPath":"/films/A Film/a.mkv","downloadClient":"client","downloadClientName":"client","size":"9","releaseGroup":"GRP"}}`, id, name, file, name)
}

func TestArrFilm(t *testing.T) {
	row, asked := arrServer(t, "radarr", map[string]string{"movie": `[
 {"id":7,"title":"A Film","year":2020,"tmdbId":5,"imdbId":"tt5","monitored":true,"qualityProfileId":4,"path":"/films/A Film","hasFile":true,"movieFileId":3,"movieFile":{"id":3,"path":"/films/A Film/a.mkv","relativePath":"a.mkv","size":9,"sceneName":"A.Film.2020-GRP","originalFilePath":"x/a.mkv"}},
 {"id":8,"title":"Another","tmdbId":6,"monitored":false,"path":"/films/Another","hasFile":false,"movieFileId":0}]`})
	got, err := ReadArrTitles(t.Context(), row)
	if err != nil || len(got) != 2 || len(*asked) != 1 {
		t.Fatalf("%+v %v", got, err)
	}
	if f := got[0].Film(); f == nil || *f != (ArrCopy{FileID: 3, Path: "/films/A Film/a.mkv", Size: 9, Name: "A.Film.2020-GRP"}) {
		t.Errorf("film's file: %+v", f)
	}
	if !got[0].Monitored || got[0].TMDB != 5 || got[0].QualityProfileID != 4 || got[1].Monitored || got[1].Film() != nil {
		t.Errorf("read %+v", got)
	}
}

// A show has all its episodes, each with its flag; those in one file share the copy.
func TestArrShow(t *testing.T) {
	answers := map[string]string{
		"episode?seriesId=4": `[{"id":11,"tvdbId":101,"seasonNumber":1,"episodeNumber":1,"airDate":"2020-01-02","airDateUtc":"2020-01-03T02:00:00Z","monitored":true,"hasFile":true,"episodeFileId":21},
 {"id":12,"tvdbId":102,"seasonNumber":1,"episodeNumber":2,"monitored":false,"hasFile":true,"episodeFileId":21},
 {"id":13,"tvdbId":103,"seasonNumber":1,"episodeNumber":3,"monitored":true,"hasFile":false,"episodeFileId":0}]`,
		"episodefile?seriesId=4": `[{"id":21,"seriesId":4,"seasonNumber":1,"relativePath":"Season 1/one.mkv","size":50}]`,
	}
	row, asked := arrServer(t, "sonarr", answers)
	show := ArrTitle{ID: 4, Path: "/shows/A"}
	got, err := ReadArrShow(t.Context(), row, show)
	file := &ArrCopy{FileID: 21, Path: "/shows/A/Season 1/one.mkv", Size: 50}
	want := []ArrShowEpisode{
		{TVDB: 101, Season: 1, Number: 1, AirDate: "2020-01-02", Monitored: true, Copy: file},
		{TVDB: 102, Season: 1, Number: 2, Copy: file},
		{TVDB: 103, Season: 1, Number: 3, Monitored: true},
	}
	if err != nil || !reflect.DeepEqual(got, want) || got[0].Copy != got[1].Copy {
		t.Fatalf("got %+v, %v", got, err)
	}
	// Without a file nothing but the episodes is asked for.
	answers["episode?seriesId=4"], *asked = `[{"id":13,"seasonNumber":1,"episodeNumber":3,"monitored":true}]`, nil
	if got, err = ReadArrShow(t.Context(), row, show); err != nil || len(got) != 1 || len(*asked) != 1 {
		t.Fatalf("got %+v, %v after %v", got, err, *asked)
	}
	// A file that is not listed leaves the show unread; one without episodes is read.
	answers["episode?seriesId=4"] = `[{"id":13,"seasonNumber":1,"episodeNumber":3,"episodeFileId":99}]`
	if _, err = ReadArrShow(t.Context(), row, show); err == nil {
		t.Fatal("an episode whose file is unknown was taken")
	}
	answers["episode?seriesId=4"] = `[]`
	if got, err = ReadArrShow(t.Context(), row, show); err != nil || len(got) != 0 {
		t.Fatalf("got %+v, %v", got, err)
	}
}

// How a file came in goes by its id, not by the title's newest record.
func TestArrCameIn(t *testing.T) {
	for _, tc := range []struct {
		name    string
		scene   string
		records []string
		want    ArrCopy
	}{
		{"a torrent", "Scene", []string{historyRecord("3", arrHash, "A.Film-GRP")}, ArrCopy{Name: "Scene", Hash: strings.ToLower(arrHash), From: "/downloads/A.Film-GRP/film.mkv"}},
		{"no scene name", "", []string{historyRecord("3", arrHash, "A.Film-GRP")}, ArrCopy{Name: "A.Film-GRP", Hash: strings.ToLower(arrHash), From: "/downloads/A.Film-GRP/film.mkv"}},
		{"a newer record of another file", "", []string{historyRecord("4", arrUUID, "new"), historyRecord("3", arrHash, "old")}, ArrCopy{Name: "old", Hash: strings.ToLower(arrHash), From: "/downloads/old/film.mkv"}},
		{"the newest of its own", "", []string{historyRecord("3", arrUUID, "new"), historyRecord("3", arrHash, "old")}, ArrCopy{Name: "new", Other: true, From: "/downloads/new/film.mkv"}},
		{"no download id", "", []string{historyRecord("3", "", "A.Film-GRP")}, ArrCopy{Name: "A.Film-GRP", From: "/downloads/A.Film-GRP/film.mkv"}},
		{"40 letters that are no hash", "", []string{historyRecord("3", strings.Repeat("z", 40), "post")}, ArrCopy{Name: "post", Other: true, From: "/downloads/post/film.mkv"}},
		{"another event", "", []string{strings.Replace(historyRecord("3", arrHash, "A.Film-GRP"), "downloadFolderImported", "grabbed", 1)}, ArrCopy{}},
		{"no record", "", []string{historyRecord("4", arrHash, "other")}, ArrCopy{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row, _ := arrServer(t, "radarr", map[string]string{historyPath(1): historyPage(1, len(tc.records), tc.records...)})
			came, err := ReadArrImports(t.Context(), row, map[int]bool{3: true})
			if err != nil {
				t.Fatal(err)
			}
			got := ArrCopy{Name: tc.scene}
			if from, ok := came[3]; ok {
				got.Came(from)
			}
			if got != tc.want {
				t.Errorf("got %+v", got)
			}
		})
	}
}

// The history is read page by page until every file has its record, and never whole
// without need.
func TestArrHistoryPages(t *testing.T) {
	answers := map[string]string{
		historyPath(1): historyPage(1, 3, historyRecord("1", arrHash, "one")),
		historyPath(2): historyPage(2, 3, historyRecord("2", arrHash, "two")),
		historyPath(3): historyPage(3, 3, historyRecord("3", arrHash, "three")),
	}
	for _, tc := range []struct {
		files map[int]bool
		pages int
	}{
		{nil, 0},
		{map[int]bool{1: true}, 1},
		{map[int]bool{1: true, 2: true}, 2},
		{map[int]bool{1: true, 9: true}, 3}, // 9 has no record: to the end, and no further
	} {
		row, asked := arrServer(t, "sonarr", answers)
		got, err := ReadArrImports(t.Context(), row, tc.files)
		if err != nil || len(*asked) != tc.pages {
			t.Errorf("%v: %d pages, %v, %v", tc.files, len(*asked), got, err)
		}
	}
	for _, bad := range []string{`{}`, `{"records":null}`, `[]`, `no`} {
		row, _ := arrServer(t, "sonarr", map[string]string{historyPath(1): bad})
		if _, err := ReadArrImports(t.Context(), row, map[int]bool{1: true}); err == nil {
			t.Errorf("%s was taken for a history", bad)
		}
	}
}
