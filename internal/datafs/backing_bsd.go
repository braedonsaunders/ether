//go:build darwin || freebsd

package datafs

import (
	"os"

	"golang.org/x/sys/unix"
)

// BackingOf asks what an open file is on. It can hang with a mount.
// The server of an NFS mount has only a name here.
func BackingOf(f *os.File) Backing {
	var st unix.Statfs_t
	if err := withHandle(f, func(fd uintptr) error { return unix.Fstatfs(int(fd), &st) }); err != nil {
		return Service
	}
	return backingOf(unix.ByteSliceToString(st.Fstypename[:]), "")
}
