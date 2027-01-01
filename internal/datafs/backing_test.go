package datafs

import (
	"net"
	"os"
	"path/filepath"
	"testing"
)

func TestBackingOf(t *testing.T) {
	ownAddresses(t, nil, "192.0.2.5/24")
	for _, tc := range []struct {
		fstype, server string
		want           Backing
	}{
		{"ext4", "/dev/sda1", Disk},
		{"zfs", "tank/films", Disk},
		{"overlay", "overlay", Disk},
		{"nfs4", "192.0.2.7", Disk},
		{"nfs4", "", Service},
		{"nfs", "films", Service},
		{"cifs", "//nas/films", Disk},
		{"smb3", "//nas/films", Disk},
		{"fuseblk", "/dev/sdb1", Disk},
		{"fuse.shfs", "shfs", Disk},
		{"virtiofs", "films", Disk},
		{"fuse.grpcfuse", "grpcfuse", Disk},
		{"fuse.ntfs-3g", "/dev/sdb1", Disk},
		{"9p", "films", Disk},
		{"fuse.sshfs", "nas:/films", Service},
		{"fuse.mergerfs", "a:b", Service},
		{"osxfuse", "remote:", Service},
		{"fuse.rclone", "remote:", Service},
		{"fuse.something-new", "x", Service},
		{"fuse", "x", Service},
		{"davfs", "https://dav.example/", Service},
		{"nfs", "127.0.0.1", Service},
		{"nfs", "localhost.", Service},
		{"nfs", "::1", Service},
		// macOS
		{"apfs", "/dev/disk3s1", Disk},
		{"smbfs", "//nas/films", Disk},
		{"macfuse", "remote:", Service},
		{"webdav", "http://dav.example/", Service},
		// Windows
		{"NTFS", "", Disk},
		{"exFAT", "", Disk},
		{"FUSE-rclone", "", Service},
		// nobody knows
		{"", "", Service},
		{"unrecognised filesystem 0x1234", "", Service},
	} {
		if got := backingOf(tc.fstype, tc.server); got != tc.want {
			t.Errorf("%q from %q: %v, want %v", tc.fstype, tc.server, got, tc.want)
		}
	}
	path := filepath.Join(t.TempDir(), "film")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	info, err := Inspect(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := BackingOf(f); info.Class == Local && got != Disk {
		t.Errorf("a file on %s: %v", info.Type, got)
	}
}

// A closed file gives no answer about whatever has its number now.
func TestBackingOfAClosedFile(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "film"))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if got := BackingOf(f); got != Service {
		t.Error(got)
	}
	if err := withHandle(f, func(uintptr) error { t.Error("asked"); return nil }); err == nil {
		t.Error("no error")
	}
}

// ownAddresses gives this machine the addresses, whatever the real ones are.
func ownAddresses(t *testing.T, err error, addrs ...string) {
	t.Helper()
	saved := interfaceAddrs
	t.Cleanup(func() { interfaceAddrs = saved })
	var own []net.Addr
	for _, addr := range addrs {
		ip, prefix, parseErr := net.ParseCIDR(addr)
		if parseErr != nil {
			t.Fatal(parseErr)
		}
		own = append(own, &net.IPNet{IP: ip, Mask: prefix.Mask})
	}
	interfaceAddrs = func() ([]net.Addr, error) { return own, err }
}

// An NFS server on this machine is a mount program, by whatever address.
func TestServedElsewhere(t *testing.T) {
	ownAddresses(t, nil, "192.0.2.5/24", "2001:db8::5/64", "fe80::5/64")
	for server, want := range map[string]bool{
		"192.0.2.7": true, "2001:db8::7": true, "192.0.2.5": false, "::ffff:192.0.2.5": false, "2001:db8::5": false, "fe80::5%eth0": false,
		"127.0.0.9": false, "::ffff:127.0.0.1": false, "0.0.0.0": false, "nas": false, "localhost.": false, "": false,
	} {
		if got := servedElsewhere(server); got != want {
			t.Errorf("%q: %v", server, got)
		}
	}
	ownAddresses(t, os.ErrPermission)
	if servedElsewhere("192.0.2.7") {
		t.Error("another machine, though nobody knows this one's addresses")
	}
}
