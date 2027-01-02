// Package exampletest runs example code from the same files an install receives.
package exampletest

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/kit"
)

func Pack(t *testing.T, dir string) *kit.Package {
	t.Helper()
	source, err := kit.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := kit.Pack(source)
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := kit.LoadPkgBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	return pkg
}

func Installed(pkg *kit.Package, host plugins.Host) plugins.Installed {
	return plugins.Installed{
		ID: pkg.Manifest.ID, Manifest: pkg.Manifest, Host: host,
		Files: func(path string) ([]byte, bool) {
			data, ok := pkg.Files[path]
			return data, ok
		},
	}
}
