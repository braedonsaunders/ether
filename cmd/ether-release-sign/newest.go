package main

import (
	"flag"
	"fmt"

	"github.com/braedonsaunders/ether/internal/updater"
)

// cmdNewest tells the release workflow whether a moving image tag may follow a
// release. Stable and beta are lines of their own, so a stable release or a
// hotfix can come after a beta that is further on. An image has no version
// check: whoever pulls the tag gets what it points at.
func cmdNewest(args []string) error {
	fs := flag.NewFlagSet("newest", flag.ExitOnError)
	version := fs.String("version", "", "the version about to be released (required)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	newest, err := isNewest(*version, fs.Args())
	if err != nil {
		return err
	}
	fmt.Println(newest)
	return nil
}

// isNewest reports whether no manifest at paths offers a higher version. The
// same version counts as newest: a release job that is run again finishes.
func isNewest(version string, paths []string) (bool, error) {
	if _, err := updater.ParseVersion(version); err != nil {
		return false, err
	}
	for _, path := range paths {
		m, _, err := readManifest(path)
		if err != nil {
			return false, err
		}
		if _, err := updater.ParseVersion(m.Version); err != nil {
			return false, fmt.Errorf("%s: %w", path, err)
		}
		if updater.Newer(m.Version, version) {
			return false, nil
		}
	}
	return true, nil
}
