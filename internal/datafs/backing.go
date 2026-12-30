package datafs

import (
	"net"
	"net/netip"
	"os"
	"slices"
	"strings"
)

// Backing is what reading a small piece of a file sets off.
type Backing uint8

const (
	// Service is a mounted cloud service, or anything the system says nothing
	// clear about. A small read can make such a mount download hundreds of
	// megabytes, and nothing tells beforehand.
	Service Backing = iota
	// Disk is a disk or an ordinary share. A small read stays small.
	Disk
)

// withHandle keeps the file's handle from being closed, and its number from
// going to another file, while use asks the system about it.
func withHandle(f *os.File, use func(fd uintptr) error) error {
	conn, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var used error
	if err := conn.Control(func(fd uintptr) { used = use(fd) }); err != nil {
		return err
	}
	return used
}

// backingOf goes by the names that the systems give. server is the address of
// an NFS server, where the system tells it.
func backingOf(fstype, server string) Backing {
	fstype = strings.ToLower(fstype)
	switch {
	case dockerDesktopShare(fstype):
		return Disk
	case strings.HasPrefix(fstype, "nfs") && !servedElsewhere(server):
		return Service // some mount programs are an NFS server on this machine
	}
	switch fstype {
	case "fuse.shfs", "fuseblk", "fuse.fuseblk", "fuse.ntfs-3g", "fuse.lowntfs-3g", "fuse.exfat-fuse":
		return Disk
	case "davfs", "webdav":
		return Service // networkName knows these
	case "exfat", "vfat", "msdos", "fat", "fat32", "ntfs", "refs", "apfs", "hfs", "hfsplus", "ufs", "iso9660", "cd9660", "cdfs", "udf", "squashfs":
		return Disk
	}
	// networkName knows some FUSE services too. On Windows the names begin with
	// FUSE as well.
	if !strings.HasPrefix(fstype, "fuse") && (networkName(fstype) || localName[fstype]) {
		return Disk
	}
	return Service
}

var interfaceAddrs = net.InterfaceAddrs

// servedElsewhere reports whether an NFS server's address is on another machine.
// Without one nobody knows.
func servedElsewhere(server string) bool {
	addr, err := netip.ParseAddr(server)
	if err != nil {
		return false
	}
	addr = addr.Unmap().WithZone("")
	if addr.IsLoopback() || addr.IsUnspecified() {
		return false
	}
	own, err := interfaceAddrs()
	return err == nil && !slices.ContainsFunc(own, func(a net.Addr) bool {
		prefix, err := netip.ParsePrefix(a.String())
		return err == nil && prefix.Addr().Unmap().WithZone("") == addr
	})
}

// Local mount type names. Names win over the magic: FUSE shares one magic
// for local (fuseblk) and remote (sshfs) filesystems.
var localName = map[string]bool{
	"ext2": true, "ext3": true, "ext4": true, "xfs": true, "btrfs": true, "tmpfs": true, "ramfs": true,
	"overlay": true, "zfs": true, "f2fs": true, "bcachefs": true, "ntfs3": true, "jfs": true,
	"reiserfs": true, "nilfs2": true,
}
