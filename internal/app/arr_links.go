package app

import (
	"context"
	"os"
	"path/filepath"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
)

// arrLinks says what a file of the connection, by the server's own path, is a link to:
// the text of the link alone. What it leads to need not be there, and is not looked at.
// Empty for a file that is no link, and where Ether cannot see the server's folder.
func (a *App) arrLinks(ctx context.Context, row config.ArrIntegration) func(path string) string {
	mappings := a.arrPathMappings(ctx, row)
	// A folder that is mapped nowhere can be at the same path here, also if what its
	// links lead to is not, by which it would have been discovered.
	if folders, err := collections.ReadArrRootFolders(ctx, row); err == nil {
		for _, f := range folders {
			if root := normalizeArrPath(f.Path); filepath.IsAbs(filepath.FromSlash(root)) {
				mappings = append(mappings, ArrPathMapping{ArrRoot: root, EtherRoot: filepath.FromSlash(root)})
			}
		}
	}
	return func(path string) string { return readArrLink(mappings, path) }
}

// readArrLink takes the first of the mappings by which the file is a link. It never
// leaves the mapped folder to read one.
func readArrLink(mappings []ArrPathMapping, path string) string {
	for _, m := range mappings {
		rel, ok := relativeArrPath(m.ArrRoot, path)
		if !ok {
			continue
		}
		root, err := os.OpenRoot(m.EtherRoot)
		if err != nil {
			continue
		}
		target, err := root.Readlink(filepath.FromSlash(rel))
		_ = root.Close()
		if err == nil {
			return target
		}
	}
	return ""
}
