// Command changedtests names the tests of the Go packages a pull request
// changes, for the small CI run of a contributor's pull request.
//
// It reads the changed paths from standard input, one per line and relative to
// the repository root, where it runs:
//
//	git diff --name-only HEAD^1 HEAD | go run ./scripts/ci/changedtests race
//	git diff --name-only HEAD^1 HEAD | go run ./scripts/ci/changedtests postgres
//
// Each line it prints is one go test: the -run pattern ("-" for all tests), a
// tab, and the packages. A file belongs to the nearest package above it, so a
// template or test data counts, too. Packages so large that the Go job splits
// them run only the tests of their changed test files. "postgres" leaves out the
// packages the PostgreSQL job doesn't run, and takes that job's own choice of tests
// for internal/catalog, which isn't made for PostgreSQL as a whole.
//
// It leaves nothing untested: the small run has every test without the race
// detector as well. This adds the race detector and PostgreSQL where a pull
// request works.
package main

import (
	"bufio"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

const (
	tablePath    = "scripts/ci/go-test-shards.txt"
	workflowPath = ".github/workflows/ci.yml"
)

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string, in io.Reader, out io.Writer) error {
	if len(args) != 1 || args[0] != "race" && args[0] != "postgres" {
		return errors.New("usage: changedtests race|postgres < changed paths")
	}
	var changed []string
	for scanner := bufio.NewScanner(in); scanner.Scan(); {
		changed = append(changed, scanner.Text())
	}
	packages, err := goPackages()
	if err != nil {
		return err
	}
	table, err := os.ReadFile(tablePath)
	if err != nil {
		return err
	}
	workflow, err := os.ReadFile(workflowPath)
	if err != nil {
		return err
	}
	keep, chosen := func(string) bool { return true }, []string(nil)
	if args[0] == "postgres" {
		if keep, chosen, err = onPostgres(workflow); err != nil {
			return err
		}
	}
	lines, err := plan(changed, packages, splitPackages(string(table)), keep, testNames)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(changed, func(file string) bool { return strings.HasPrefix(file, chosenPackage+"/") }) {
		for _, pattern := range chosen {
			lines = append(lines, pattern+"\t./"+chosenPackage)
		}
	}
	for _, line := range lines {
		fmt.Fprintln(out, line)
	}
	return nil
}

// goPackages returns the directories of the module's packages, slash-separated
// and relative to the root.
func goPackages() (map[string]bool, error) {
	cmd := exec.Command("go", "list", "-f", "{{.ImportPath}}", "./...")
	cmd.Stderr = os.Stderr
	list, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list: %w", err)
	}
	const module = "github.com/braedonsaunders/ether/"
	packages := map[string]bool{}
	for line := range strings.Lines(string(list)) {
		if dir, ok := strings.CutPrefix(strings.TrimSpace(line), module); ok {
			packages[dir] = true
		}
	}
	if len(packages) == 0 {
		return nil, errors.New("go list found no package")
	}
	return packages, nil
}

// splitPackages returns the directories the table runs in parts. "/..." counts for
// the directory itself: what lies below is small.
func splitPackages(table string) map[string]bool {
	split := map[string]bool{}
	for line := range strings.Lines(table) {
		fields := strings.Fields(line)
		if len(fields) < 5 || fields[0] != "linux" || fields[3] == "-" && fields[4] == "-" {
			continue
		}
		for _, pattern := range strings.Split(fields[2], ",") {
			split[strings.TrimSuffix(strings.TrimPrefix(pattern, "./"), "/...")] = true
		}
	}
	return split
}

// chosenPackage is the package of which the PostgreSQL job runs only some tests.
const chosenPackage = "internal/catalog"

// onPostgres reports for a package directory whether the PostgreSQL job runs all of
// its tests, and the -run patterns of the job for chosenPackage.
func onPostgres(workflow []byte) (keep func(dir string) bool, chosen []string, err error) {
	var doc struct {
		Jobs struct {
			Postgres struct {
				Strategy struct {
					Matrix struct {
						Package []string
						Include []struct{ Package, Run string }
					}
				}
			}
		}
	}
	if err := yaml.Unmarshal(workflow, &doc); err != nil {
		return nil, nil, err
	}
	matrix := doc.Jobs.Postgres.Strategy.Matrix
	if len(matrix.Package) == 0 {
		return nil, nil, fmt.Errorf("%s: the PostgreSQL job lists no package", workflowPath)
	}
	trees := slices.Clone(matrix.Package)
	for _, row := range matrix.Include {
		if "internal/"+row.Package != chosenPackage {
			trees = append(trees, row.Package)
		} else if row.Run != "" {
			chosen = append(chosen, row.Run)
		}
	}
	if len(chosen) == 0 {
		return nil, nil, fmt.Errorf("%s: the PostgreSQL job chooses no test of %s", workflowPath, chosenPackage)
	}
	return func(dir string) bool {
		return slices.ContainsFunc(trees, func(tree string) bool {
			return dir == "internal/"+tree || strings.HasPrefix(dir, "internal/"+tree+"/")
		})
	}, chosen, nil
}

func plan(changed []string, packages, split map[string]bool, keep func(string) bool, names func(file string) ([]string, error)) ([]string, error) {
	whole := map[string]bool{}
	some := map[string][]string{}
	for _, file := range changed {
		dir := path.Dir(file)
		for dir != "." && !packages[dir] {
			dir = path.Dir(dir)
		}
		if dir == "." || !keep(dir) {
			continue
		}
		if !split[dir] {
			whole[dir] = true
			continue
		}
		if path.Dir(file) != dir || !strings.HasSuffix(file, "_test.go") {
			continue
		}
		tests, err := names(file)
		if err != nil {
			return nil, err
		}
		some[dir] = append(some[dir], tests...)
	}
	var lines []string
	if len(whole) > 0 {
		dirs := []string{}
		for dir := range whole {
			dirs = append(dirs, "./"+dir)
		}
		slices.Sort(dirs)
		lines = append(lines, "-\t"+strings.Join(dirs, " "))
	}
	for dir, tests := range some {
		if len(tests) == 0 {
			continue
		}
		slices.Sort(tests)
		lines = append(lines, "^("+strings.Join(slices.Compact(tests), "|")+")$\t./"+dir)
	}
	slices.Sort(lines)
	return lines, nil
}

// testNames returns the tests a test file declares. A deleted file has none.
func testNames(file string) ([]string, error) {
	parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, decl := range parsed.Decls {
		if f, ok := decl.(*ast.FuncDecl); ok && f.Recv == nil && strings.HasPrefix(f.Name.Name, "Test") && f.Name.Name != "TestMain" {
			names = append(names, f.Name.Name)
		}
	}
	return names, nil
}
