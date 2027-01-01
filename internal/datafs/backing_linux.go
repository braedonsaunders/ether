package datafs

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// BackingOf asks what an open file is on. It can hang with a mount.
func BackingOf(f *os.File) Backing {
	info, mount, err := InspectMount(f)
	if err != nil || mount.Type == "" {
		return Service // the magic number alone doesn't tell FUSE or NFS apart
	}
	if info.Type == "fuse.mergerfs" {
		return mergedBacking(f)
	}
	return backingOf(info.Type, mount.Server)
}

// mergedBacking looks at the file that a mergerfs file really is. A link in a
// branch can lead to another mount, and so can a mount on the file itself.
// Often the file is not visible here, and then nothing is known but FUSE.
func mergedBacking(f *os.File) Backing {
	name := make([]byte, unix.PathMax)
	n := 0
	err := withHandle(f, func(fd uintptr) (err error) {
		n, err = unix.Fgetxattr(int(fd), "user.mergerfs.fullpath", name)
		return err
	})
	if err != nil || n <= 0 {
		return Service
	}
	merged, err := f.Stat()
	if err != nil {
		return Service
	}
	return branchBacking(string(name[:n]), merged)
}

func branchBacking(path string, merged os.FileInfo) Backing {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return Service
	}
	// O_PATH names the file without opening it for the filesystem behind it.
	fd, err := unix.Open(real, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		return Service
	}
	file := os.NewFile(uintptr(fd), real)
	defer file.Close()
	// Another folder can have the same name in here.
	branch, err := file.Stat()
	if err != nil || branch.Size() != merged.Size() || !branch.ModTime().Equal(merged.ModTime()) {
		return Service
	}
	info, mount, err := InspectMount(file)
	if err != nil || mount.Type == "" || info.Type == "fuse.mergerfs" || backingOf(info.Type, mount.Server) != Disk {
		return Service
	}
	return Disk
}
