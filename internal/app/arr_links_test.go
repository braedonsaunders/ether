package app

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// The text of a link is read whether what it leads to is there or not, and only below
// a mapped folder.
func TestReadArrLink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating links needs a right of its own")
	}
	here, outside := t.TempDir(), t.TempDir()
	const target = "/mnt/not-here/A.Film.2020-GRP/a.film.mkv"
	for _, err := range []error{
		os.Mkdir(filepath.Join(here, "A Film"), 0o755),
		os.Symlink(target, filepath.Join(here, "A Film", "a.mkv")),
		os.WriteFile(filepath.Join(here, "A Film", "file.mkv"), nil, 0o600),
		os.Symlink(target, filepath.Join(outside, "a.mkv")),
		os.Symlink(outside, filepath.Join(here, "away")),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	maps := []ArrPathMapping{{ArrRoot: "/films", EtherRoot: filepath.Join(here, "missing")}, {ArrRoot: "/films", EtherRoot: here}, {ArrRoot: "D:/films", EtherRoot: here}}
	for path, want := range map[string]string{
		"/films/A Film/a.mkv":    target,
		`d:\films\A Film\a.mkv`:  target,
		"/films/A Film/file.mkv": "", // no link
		"/films/A Film/b.mkv":    "",
		"/other/A Film/a.mkv":    "", // mapped nowhere
		"/films/../a.mkv":        "",
		"/films/away/a.mkv":      "", // the way there leaves the folder
	} {
		if got := readArrLink(maps, path); got != want {
			t.Errorf("%s: %q", path, got)
		}
	}
}
