package experience

import (
	"context"
	"errors"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
	"slices"
	"strings"
	"testing"
)

type exportTestLibrary struct {
	importLibraries
	legacy  bool
	timeout string
}

func (l *exportTestLibrary) ImportSupport(context.Context, core.Library) ([]string, bool, bool) {
	return nil, true, !l.legacy
}

func (l *exportTestLibrary) Item(_ context.Context, k core.RatingKey) (PluginItemView, error) {
	return l.views[k], nil
}
func (l *exportTestLibrary) IdentifyTracks(ctx context.Context, _ core.Library, tracks []core.ImportTrack) ([]core.ImportMatch, error) {
	if _, ok := ctx.Deadline(); !ok {
		panic("unbounded lookup")
	}
	l.asked++
	if l.timeout == tracks[0].Title {
		return nil, context.DeadlineExceeded
	}
	key := map[string]int64{"Red": 1, "Blue": 2, "Gold": 3}[tracks[0].Title]
	if key == 0 {
		panic("unexpected metadata request")
	}
	by := "local"
	if tracks[0].Album == "Clouds" {
		by = "another_album"
	}
	return []core.ImportMatch{{Index: 0, Key: core.PluginKey(key), By: by}}, nil
}
func TestExportApplyResume(t *testing.T) {
	ctx := t.Context()
	v := &core.User{ID: 6, AllowedLibraries: []core.LibraryID{9}}
	l := &exportTestLibrary{}
	l.views = map[core.RatingKey]PluginItemView{}
	for seq := int64(1); seq <= 3; seq++ {
		key := core.PluginKey(seq)
		l.views[key] = PluginItemView{Playable: true, Library: core.Library{ID: 9, Source: core.LibraryPlugin}, Title: core.Title{Key: key, LibraryID: 9, Title: "Demo", ParentTitle: "Windows", MBItemType: "Audio"}}
	}
	lists := state.New(store.OpenTest(t), state.Options{}).Playlists()
	saved := map[core.RatingKey]bool{}
	d := ServiceDeps{LibraryPresentation: func(_ core.Presentations, mt core.MediaType) (core.MediaType, string, bool) { return mt, "music", true }, Playlists: lists, Active: func(context.Context, int64) (*core.User, error) { return v, nil }, PluginLibraries: l,
		IsFavoriteMany: func(context.Context, *core.User, []core.RatingKey) (map[core.RatingKey]bool, error) {
			copy := map[core.RatingKey]bool{}
			for k, v := range saved {
				copy[k] = v
			}
			return copy, nil
		},
		Favorites: func(_ context.Context, _ *core.User, key core.RatingKey, on bool) (bool, error) {
			saved[key] = on
			return on, nil
		}}
	run := func(name, body string, want, miss int) {
		t.Helper()
		s := &Service{d: d}
		id, err := s.StartPlaylistImport(ctx, v, frontend.PlaylistImportRequest{Library: 9, FileFormat: "json", FileName: name, FileText: body})
		if err != nil {
			t.Fatal(err)
		}
		j, _ := s.importRegistry().get(id)
		<-j.finished
		{
			result, err := s.PlaylistImport(ctx, v, id)
			if err != nil || result.State == "failed" {
				t.Fatalf("job %s %d %v", result.Error, result.Done, err)
			}
			if result.State == "done" {
				if result.Done != result.Total || len(result.Unmatched) != miss || result.Applied == nil || *result.Applied != want {
					t.Fatalf("done %d/%d missed %d applied %v", result.Done, result.Total, len(result.Unmatched), result.Applied)
				}
				if _, err := s.SavePlaylistImport(ctx, v, id, "again", nil, nil); err == nil {
					t.Fatal("second save allowed")
				}
				return
			}
		}
		t.Fatal("unexpected state")
	}
	data := `{"playlists":[{"name":"Fog","items":[{"track":{"trackName":"Red"}},` + strings.Repeat(`{"track":{"trackUri":"demo"}},`, 499) + `{"track":{"trackName":"Blue"}}]},{"name":"Fog","items":[{"track":{"trackName":"Gold"}}]}]}`
	run("Playlist1.json", data, 3, 499)
	run("Playlist1.json", data, 0, 499)
	got, err := lists.List(ctx, v.ID)
	if err != nil || len(got) != 2 || len(got[0].Items)+len(got[1].Items) != 3 {
		t.Fatalf("%v %v", got, err)
	}
	library := `{"tracks":[{"track":"Red"}],"albums":[{"album":"Blue","artist":"Gold"}],"artists":[{"name":"Gold"}]}`
	run("YourLibrary.json", library, 3, 0)
	run("YourLibrary.json", library, 0, 0)
	if len(saved) != 3 || l.asked != 12 {
		t.Fatalf("saved %d asked %d", len(saved), l.asked)
	}

	repeated := `{"playlists":[{"name":"Five hundred","items":[` + strings.TrimSuffix(strings.Repeat(`{"track":{"trackName":"Red"}},{"track":{"trackName":"Blue"}},`, 250), ",") + `]}]}`
	old := d.Active
	start := l.asked
	d.Active = func(ctx context.Context, id int64) (*core.User, error) {
		if l.asked-start > 150 {
			return nil, errors.New("stop")
		}
		return v, nil
	}
	s := &Service{d: d}
	id, err := s.StartPlaylistImport(ctx, v, frontend.PlaylistImportRequest{Library: 9, FileFormat: "json", FileName: "Many.json", FileText: repeated})
	if err != nil {
		t.Fatal(err)
	}
	job, _ := s.importRegistry().get(id)
	<-job.finished
	if *job.progress.Applied != 150 || job.state != "failed" {
		t.Fatalf("interrupted %d %v", *job.progress.Applied, job.state)
	}
	d.Active = old
	run("Many.json", repeated, 350, 0)
	run("Many.json", repeated, 0, 0)
	got, err = lists.List(ctx, v.ID)
	if err != nil || len(got) != 3 {
		t.Fatal(err)
	}
	for _, p := range got {
		if p.Title != "Five hundred" {
			continue
		}
		if len(p.Items) != 500 {
			t.Fatal(len(p.Items))
		}
		for i, key := range p.Items {
			if key != core.PluginKey(int64(i%2+1)) {
				t.Fatal(i, key)
			}
		}
	}

	l.timeout = "Blue"
	body := `{"playlists":[{"name":"Mix","items":[{"track":{"trackName":"Red","albumName":"Clouds"}},{"track":{"trackName":"Blue"}},{"track":{"trackName":"Gold"}}]}]}`
	s = &Service{d: d}
	id, err = s.StartPlaylistImport(ctx, v, frontend.PlaylistImportRequest{Library: 9, FileFormat: "json", FileName: "Mix.json", FileText: body})
	if err != nil {
		t.Fatal(err)
	}
	job, _ = s.importRegistry().get(id)
	<-job.finished
	res, err := s.PlaylistImport(ctx, v, id)
	if err != nil || res.State != "failed" || *res.Applied != 1 || len(res.Unresolved) != 1 || res.Unresolved[0].Index != 1 || len(res.Matched) != 1 || res.Matched[0].Source.Album != "Clouds" || res.Matched[0].Title.ParentTitle != "Windows" {
		t.Fatalf("prefix %#v, %v", res, err)
	}
	l.timeout = ""
	run("Mix.json", body, 2, 0)
	for _, row := range []struct {
		id, name string
		applied  int
	}{{"11", "Mix", 1}, {"22", "Mix", 1}, {"11", "Renamed", 0}} {
		id, err = s.StartPlaylistImport(ctx, v, frontend.PlaylistImportRequest{Library: 9, FileFormat: "csv", FileName: row.name + ".csv", FileText: "Playlist ID,Playlist Title\n" + row.id + "," + row.name + "\nVideo ID,Song Title,Artist Name\n123,Red,Mock"})
		if err != nil {
			t.Fatal(err)
		}
		job, _ = s.importRegistry().get(id)
		<-job.finished
		if job.state != "done" || *job.progress.Applied != row.applied {
			t.Fatal(row, job.state, *job.progress.Applied)
		}
	}
	got, err = lists.List(ctx, v.ID)
	var lengths []int
	for _, p := range got {
		if p.Title == "Mix" {
			lengths = append(lengths, len(p.Items))
			for i, k := range p.Items {
				if k != core.PluginKey(int64(i+1)) {
					t.Fatal("recovered order", p.Items)
				}
			}
		}
	}
	slices.Sort(lengths)
	if err != nil || !slices.Equal(lengths, []int{1, 1, 3}) {
		t.Fatal(err, lengths)
	}
	d.IsFavoriteMany = func(context.Context, *core.User, []core.RatingKey) (map[core.RatingKey]bool, error) {
		return nil, errors.New("flags unavailable")
	}
	s = &Service{d: d}
	req := frontend.PlaylistImportRequest{Library: 9, FileFormat: "json", FileName: "YourLibrary.json", FileText: library}
	id, err = s.StartPlaylistImport(ctx, v, req)
	if err != nil {
		t.Fatal(err)
	}
	job, _ = s.importRegistry().get(id)
	<-job.finished
	if job.state != "failed" || *job.progress.Applied != 0 {
		t.Fatal("reported additions after failed flags lookup")
	}
	l.legacy = true
	if _, err = s.StartPlaylistImport(ctx, v, req); !errors.Is(err, core.ErrUnsupportedImport) {
		t.Fatal("legacy matcher accepted", err)
	}
}
