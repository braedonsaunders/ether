package app

import (
	"os"
	"path/filepath"

	"github.com/braedonsaunders/ether/internal/localmedia/scan"
)

type localArrScanFolder struct {
	path     string
	resolved bool
}

// localArrScanPaths belongs to one Arr lookup for a local root.
type localArrScanPaths struct {
	root    string
	folders map[string]localArrScanFolder
	links   *scan.LinkResolver
}

func newLocalArrScanPaths(root string) *localArrScanPaths {
	paths := &localArrScanPaths{folders: make(map[string]localArrScanFolder)}
	paths.root = paths.folder(filepath.Clean(root)).path
	return paths
}

func newLocalArrScanPathsWithLinks(root string, linkPaths scan.LinkPaths) *localArrScanPaths {
	paths := newLocalArrScanPaths(root)
	if len(linkPaths.Mounts) > 0 || linkPaths.Translate != nil {
		lr := scan.NewLinkResolver([]string{filepath.Clean(root)}, linkPaths)
		paths.links = &lr
	}
	return paths
}

func (p *localArrScanPaths) folder(dir string) localArrScanFolder {
	folder, ok := p.folders[dir]
	if !ok {
		folder.path, folder.resolved = resolveArrFolder(dir)
		p.folders[dir] = folder
	}
	return folder
}

func (p *localArrScanPaths) relative(path string) (string, bool) {
	path = filepath.Clean(path)
	dir := filepath.Dir(path)
	if !filepath.IsAbs(path) || dir == path {
		return canonicalFolderRel(p.root, p.folder(path).path)
	}

	folder := p.folder(dir)
	leaf := filepath.Base(path)
	canonical := filepath.Join(folder.path, leaf)
	if folder.resolved {
		// Lstat checks the final component without following it. File links
		// still need link validation so approved mounts match under the link
		// path while unapproved escapes stay rejected.
		info, err := os.Lstat(canonical)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				if p.links != nil {
					if _, inRoot := canonicalFolderRel(p.root, folder.path); inRoot {
						if _, lerr := p.links.Resolve(canonical); lerr == nil {
							canonical = filepath.Join(folder.path, localArrLeafName(canonical))
						} else {
							canonical = canonicalFolder(path)
						}
					} else {
						canonical = canonicalFolder(path)
					}
				} else {
					canonical = canonicalFolder(path)
				}
			} else {
				canonical = filepath.Join(folder.path, localArrLeafName(canonical))
			}
		}
	}
	// If the leaf is missing or inaccessible, the old walk falls back to
	// the canonical parent and appends the original leaf.
	return canonicalFolderRel(p.root, canonical)
}
