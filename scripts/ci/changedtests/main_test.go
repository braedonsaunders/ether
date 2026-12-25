package main

import (
	"os"
	"slices"
	"strings"
	"testing"
)

func TestPlanNamesTheChangedPackages(t *testing.T) {
	packages := map[string]bool{"internal/app": true, "internal/core": true, "internal/frontends/plex": true, "internal/frontends/plex/model": true, "internal/store": true}
	split := splitPackages(`# comment
linux    app-1    ./internal/app                 ^Test[A]  -
linux    app-2    ./internal/app                 -  ^Test[A]
linux    plex-a   ./internal/frontends/plex/...  ^Test[A-F]  -
linux    core     ./internal/core                -  -
windows  store    ./internal/store               ^TestA  -
`)
	files := map[string][]string{
		"internal/app/b_test.go":            {"TestTwo", "TestOne"},
		"internal/app/c_test.go":            {"TestOne"},
		"internal/frontends/plex/a_test.go": nil, // deleted
	}
	names := func(file string) ([]string, error) { return files[file], nil }
	all := func(string) bool { return true }
	for name, c := range map[string]struct {
		changed []string
		keep    func(string) bool
		want    []string
	}{
		"nothing of Go":              {[]string{"README.md", "web/src/App.tsx", ".github/workflows/ci.yml", "go.mod"}, all, nil},
		"small packages whole":       {[]string{"internal/core/types.go", "internal/store/a_test.go", "internal/core/b.go"}, all, []string{"-\t./internal/core ./internal/store"}},
		"test data and templates":    {[]string{"internal/core/testdata/deep/x.json"}, all, []string{"-\t./internal/core"}},
		"a large one by its tests":   {[]string{"internal/app/a.go", "internal/app/b_test.go", "internal/app/c_test.go"}, all, []string{"^(TestOne|TestTwo)$\t./internal/app"}},
		"a large one without tests":  {[]string{"internal/app/a.go"}, all, nil},
		"a deleted test file":        {[]string{"internal/frontends/plex/a_test.go"}, all, nil},
		"small, below a large one":   {[]string{"internal/frontends/plex/model/m.go"}, all, []string{"-\t./internal/frontends/plex/model"}},
		"a package that isn't there": {[]string{"internal/gone/x.go"}, all, nil},
		"only what is wanted":        {[]string{"internal/core/a.go", "internal/store/a.go"}, func(dir string) bool { return dir == "internal/store" }, []string{"-\t./internal/store"}},
	} {
		got, err := plan(c.changed, packages, split, c.keep, names)
		if err != nil || !slices.Equal(got, c.want) {
			t.Errorf("%s: %q, %v, want %q", name, got, err, c.want)
		}
	}
}

// The real files: what the table splits is split here, and PostgreSQL runs what its
// job runs whole.
func TestRealTableAndWorkflow(t *testing.T) {
	t.Chdir("../../..")
	table, err := os.ReadFile(tablePath)
	if err != nil {
		t.Fatal(err)
	}
	split := splitPackages(string(table))
	for _, dir := range []string{"internal/app", "internal/catalog", "internal/livetv", "internal/frontends/plex"} {
		if !split[dir] {
			t.Errorf("%s would run whole with the race detector", dir)
		}
	}
	workflow, err := os.ReadFile(workflowPath)
	if err != nil {
		t.Fatal(err)
	}
	keep, chosen, err := onPostgres(workflow)
	if err != nil {
		t.Fatal(err)
	}
	if len(chosen) < 2 {
		t.Errorf("chosen tests of %s: %q", chosenPackage, chosen)
	}
	for file, want := range map[string]int{"internal/catalog/store.go": len(chosen), "internal/calendar/calendar.go": 0} {
		var out strings.Builder
		if err := run([]string{"postgres"}, strings.NewReader(file+"\n"), &out); err != nil {
			t.Fatal(err)
		}
		if got := strings.Count(out.String(), "\t./"+chosenPackage+"\n"); got != want {
			t.Errorf("%s: %d choices of %s, want %d: %q", file, got, chosenPackage, want, out.String())
		}
	}
	for dir, want := range map[string]bool{"internal/store": true, "internal/app": true, "internal/artwork/service": true, "internal/frontends/plex": true, "internal/admin/sub": true,
		"internal/catalog": false, "internal/artwork": false, "internal/usenet": false, "internal/storeroom": false} {
		if keep(dir) != want {
			t.Errorf("PostgreSQL for %s: %v, want %v", dir, !want, want)
		}
	}
	tests, err := testNames("scripts/ci/changedtests/main_test.go")
	if err != nil || !slices.Contains(tests, "TestRealTableAndWorkflow") || slices.ContainsFunc(tests, func(n string) bool { return !strings.HasPrefix(n, "Test") }) {
		t.Errorf("tests of this file: %q, %v", tests, err)
	}
}
