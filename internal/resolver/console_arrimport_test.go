package resolver

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestConsoleImportsArrProfiles(t *testing.T) {
	f := newImportFixture(t, true)
	items := []string{arrLeaf(3, "WEBDL-1080p", true)}
	quality := ArrQuality{App: AppSonarr,
		Profiles: []json.RawMessage{
			arrProfileJSON(1, "Shows", `"cutoff":3`, items, arrScore(5, "Codec", 40)),
			arrProfileJSON(2, "Shows", `"cutoff":3`, items, arrScore(5, "Codec", 0)),
			arrProfileJSON(3, "Nothing", `"cutoff":1`, []string{arrLeaf(1, "SDTV", true)}, ""),
		},
		Formats: []json.RawMessage{arrFormatJSON(5, "Codec", arrSpec("ReleaseTitleSpecification", false, "value", "x265"))}}
	var reads []bool // whether each asked for the formats
	f.srv.Config.Handler = f.svc.ConsoleHandler(ConsoleDeps{
		SaveConfig: func(mutate func(*config.Config) error) error {
			next := f.cfg
			next.Quality.Profiles = slices.Clone(f.cfg.Quality.Profiles)
			next.Resolver.CustomFormats = slices.Clone(f.cfg.Resolver.CustomFormats)
			if err := mutate(&next); err != nil {
				return err
			}
			f.cfg = next
			f.svc.UpdateConfig(next)
			return nil
		},
		ArrConnections: func() []ArrConnection { return []ArrConnection{{ID: "s", App: AppSonarr, Name: "Home"}} },
		ReadArrQuality: func(_ context.Context, id string, formats bool) (ArrQuality, error) {
			reads = append(reads, formats)
			switch id {
			case "s":
				return quality, nil
			case "down":
				return ArrQuality{}, errors.New("Couldn't reach Sonarr at that address")
			}
			return ArrQuality{}, core.ErrNotFound
		},
	})
	var connections struct{ Items []ArrConnection }
	if code := f.do(t, "GET", "/arr", "", &connections); code != 200 || len(connections.Items) != 1 || connections.Items[0].Name != "Home" {
		t.Fatalf("connections %d %+v", code, connections)
	}
	var list struct{ Items []TrashProfile }
	if code := f.do(t, "GET", "/arr/s/profiles", "", &list); code != 200 || len(list.Items) != 3 || list.Items[0].Formats != 1 || list.Items[1].Formats != 0 {
		t.Fatalf("profiles %d %+v", code, list)
	}
	if !slices.Equal(reads, []bool{false}) {
		t.Errorf("listing read the formats: %v", reads)
	}
	var preview struct{ Items []arrImportPreview }
	if code := f.do(t, "POST", "/arr/s/preview", `{"profiles":["1","2","3","9"]}`, &preview); code != 200 || len(preview.Items) != 4 {
		t.Fatalf("preview %d %+v", code, preview)
	}
	if a, b := preview.Items[0].Plan, preview.Items[1].Plan; a == nil || b == nil || a.Profile.Name != "Shows" || b.Profile.Name != "Shows (2)" {
		t.Fatalf("plans %+v %+v", a, b)
	}
	for i, want := range map[int]string{2: "None of its enabled qualities can be streamed (SDTV).", 3: "The connection has no such profile."} {
		if got := preview.Items[i]; got.Plan != nil || got.Error != want {
			t.Errorf("preview %d %+v, want %q", i, got, want)
		}
	}
	before := len(f.cfg.Quality.Profiles)
	var e apiError
	for name, tc := range map[string]struct {
		path, body string
		code       int
	}{
		"none chosen":     {"/arr/s/import", `{"profiles":[]}`, 400},
		"one refused":     {"/arr/s/import", `{"profiles":[{"id":"1"},{"id":"3"}]}`, 400},
		"one name twice":  {"/arr/s/import", `{"profiles":[{"id":"1","name":"A"},{"id":"2","name":"A"}]}`, 409},
		"a name in use":   {"/arr/s/import", `{"profiles":[{"id":"1","name":"A"},{"id":"2","name":"1080p"}]}`, 409},
		"one twice":       {"/arr/s/import", `{"profiles":[{"id":"1","name":"A"},{"id":"1","name":"B"}]}`, 400},
		"previewed twice": {"/arr/s/preview", `{"profiles":["1","1"]}`, 400},
		"no connection":   {"/arr/x/import", `{"profiles":[{"id":"1"}]}`, 404},
		"not answering":   {"/arr/down/preview", `{"profiles":["1"]}`, 502},
		"list, none such": {"/arr/x/profiles", "", 404},
	} {
		method := "POST"
		if tc.body == "" {
			method = "GET"
		}
		if code := f.do(t, method, tc.path, tc.body, &e); code != tc.code || e.Error.Message == "" || len(f.cfg.Quality.Profiles) != before {
			t.Errorf("%s: %d %+v with %d profiles, want %d and %d", name, code, e, len(f.cfg.Quality.Profiles), tc.code, before)
		}
	}
	var applied struct {
		Names        []string
		FormatsAdded int
	}
	if code := f.do(t, "POST", "/arr/s/import", `{"profiles":[{"id":"1","name":"TV"},{"id":"2"}]}`, &applied); code != 200 ||
		!slices.Equal(applied.Names, []string{"TV", "Shows"}) || applied.FormatsAdded != 1 || len(f.cfg.Quality.Profiles) != before+2 {
		t.Fatalf("import %d %+v", code, applied)
	}
	// Without names it gives those of the preview.
	if code := f.do(t, "POST", "/arr/s/preview", `{"profiles":["1","2"]}`, &preview); code != 200 {
		t.Fatalf("preview %d", code)
	}
	want := []string{preview.Items[0].Plan.Profile.Name, preview.Items[1].Plan.Profile.Name}
	if code := f.do(t, "POST", "/arr/s/import", `{"profiles":[{"id":"1"},{"id":"2"}]}`, &applied); code != 200 ||
		!slices.Equal(applied.Names, want) || want[0] == want[1] {
		t.Fatalf("import %d %v, previewed %v", code, applied.Names, want)
	}
}
