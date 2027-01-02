package scan

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// storage describes a library's mount. A transient volume number is only
// useful on filesystems where the OS doesn't assign it anew on each mount.
type storage struct {
	id       string
	network  bool
	volatile bool
	// hostShared marks a folder that another operating system shares into
	// this one, as Docker Desktop, WSL and virtual machines do.
	hostShared bool
}

// HostShared reports a folder on such a mount. Files that the host writes there
// raise no events here, although the folder can be watched.
func HostShared(path string) (bool, error) {
	dir, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer dir.Close()
	return storageOf(dir).hostShared, nil
}

func hostSharedFilesystem(name string) bool {
	switch strings.TrimPrefix(name, "fuse.") {
	case "9p", "virtiofs", "fakeowner", "grpcfuse", "osxfs", "vboxsf", "vmhgfs", "vmhgfs-fuse":
		return true
	}
	return false
}

// DeferMediaProbe reports whether the mounted root should probe media on use.
func DeferMediaProbe(path string) (bool, error) {
	dir, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer dir.Close()
	return storageOf(dir).volatile, nil
}

// assumedDisk is the folder AssumeDisk named, set before any test runs.
var assumedDisk string

// AssumeDisk is for the tests of a package. Files below folder count as files on
// an ordinary disk, also where that is a tmpfs or a container's overlay.
func AssumeDisk(folder string) { assumedDisk = filepath.Clean(folder) + string(filepath.Separator) }

func storageOf(dir *os.File) storage {
	if assumedDisk != "" && strings.HasPrefix(dir.Name(), assumedDisk) {
		return storage{}
	}
	return storageFor(dir)
}

// windowsDriveRemote is DRIVE_REMOTE, the drive type of a network drive.
const windowsDriveRemote = 4

// windowsNetworkVolume decides from what Windows reports about a volume whether
// it counts as network storage. WinFsp names the volumes of rclone, sshfs-win
// and other FUSE programs "FUSE" or "FUSE-…" and may still call the drive a
// fixed disk, so the drive type alone does not tell.
func windowsNetworkVolume(driveType uint32, fileSystem string) bool {
	return driveType == windowsDriveRemote || fileSystem == "FUSE" || strings.HasPrefix(fileSystem, "FUSE-")
}

// Only persist the digest. SMB mount sources can include account names.
func storageID(kind string, fields ...string) string {
	return fmt.Sprintf("%s:%x", kind, sha256.Sum256([]byte(strings.Join(fields, "\x00"))))
}

func virtualFilesystem(name string) bool {
	switch name {
	case "overlay", "overlayfs", "unionfs", "aufs", "nullfs", "tmpfs", "ramfs",
		"9p", "virtiofs", "fakeowner", "grpcfuse", "macfuse", "osxfuse", "osxfs":
		return true
	default:
		return strings.HasPrefix(name, "fuse")
	}
}
