//go:build !linux && !darwin && !windows && !freebsd

package datafs

import "os"

// BackingOf has nobody to ask here.
func BackingOf(*os.File) Backing { return Service }
