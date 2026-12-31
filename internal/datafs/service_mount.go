package datafs

import "strings"

// Service reports a mount that shows the files of one service or server, so
// that its top is the top of what is there. A FUSE file system that joins or
// changes local folders is none.
func (m Mount) Service() bool {
	if m.Point == "" || m.Point == "/" {
		return false
	}
	if networkName(m.Type) || m.Type == "fuse" {
		return true
	}
	sub, fuse := strings.CutPrefix(m.Type, "fuse.")
	if !fuse {
		return false
	}
	switch sub {
	case "mergerfs", "shfs", "unionfs", "unionfs-fuse", "fuse-overlayfs", "bindfs", "encfs", "gocryptfs", "cryfs", "ntfs-3g", "exfat", "lxcfs", "portal",
		"grpcfuse", "osxfs": // a desktop's own folders in its containers
		return false
	}
	return true
}
