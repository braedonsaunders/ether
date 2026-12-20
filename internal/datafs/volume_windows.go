package datafs

import (
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// SameVolume reports whether two existing paths draw from the same filesystem.
func SameVolume(a, b string) bool {
	left, err := volumeRoot(a)
	if err != nil {
		return false
	}
	right, err := volumeRoot(b)
	return err == nil && strings.EqualFold(left, right)
}

func volumeRoot(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	ptr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", err
	}
	var root [windows.MAX_PATH]uint16
	if err := windows.GetVolumePathName(ptr, &root[0], uint32(len(root))); err != nil {
		return "", err
	}
	var name [windows.MAX_PATH]uint16
	if err := windows.GetVolumeNameForVolumeMountPoint(&root[0], &name[0], uint32(len(name))); err == nil {
		return windows.UTF16ToString(name[:]), nil
	}
	return windows.UTF16ToString(root[:]), nil
}
