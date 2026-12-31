//go:build !linux

package datafs

// Mount is only known on Linux.
type Mount struct{ Type, Source, Root, Point string }

// MountOf knows nothing here.
func MountOf(string) Mount { return Mount{} }
