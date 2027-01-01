package datafs

import (
	"os"

	"golang.org/x/sys/windows"
)

// BackingOf asks what an open file is on. It can hang with a mount. A share
// answers with the name of the filesystem behind it.
func BackingOf(f *os.File) Backing {
	var name [64]uint16
	if err := withHandle(f, func(fd uintptr) error {
		return windows.GetVolumeInformationByHandle(windows.Handle(fd), nil, 0, nil, nil, nil, &name[0], uint32(len(name)))
	}); err != nil {
		return Service
	}
	return backingOf(windows.UTF16ToString(name[:]), "")
}
