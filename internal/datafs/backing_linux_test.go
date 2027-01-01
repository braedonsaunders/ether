package datafs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The file behind a mergerfs file decides, not the folder that names it. When
// anything about it is unclear, it counts as a mounted service.
func TestBranchBacking(t *testing.T) {
	dir := t.TempDir()
	real, link, other := filepath.Join(dir, "real", "film"), filepath.Join(dir, "branch", "film"), filepath.Join(dir, "other")
	for _, folder := range []string{filepath.Dir(real), filepath.Dir(link)} {
		if err := os.Mkdir(folder, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for path, content := range map[string]string{real: "film", other: "another"} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	merged, err := os.Stat(real)
	if err != nil {
		t.Fatal(err)
	}
	saved := mountinfoPath
	t.Cleanup(func() { mountinfoPath = saved })
	raw, err := os.ReadFile(saved)
	if err != nil {
		t.Fatal(err)
	}
	mounts := func(fstype string) { // the same mounts under another type
		var out strings.Builder
		for line := range strings.Lines(string(raw)) {
			before, after, _ := strings.Cut(line, " - ")
			_, rest, _ := strings.Cut(after, " ")
			out.WriteString(before + " - " + fstype + " " + rest)
		}
		mountinfoPath = filepath.Join(t.TempDir(), "mountinfo")
		if err := os.WriteFile(mountinfoPath, []byte(out.String()), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, path, fstype string
		want               Backing
	}{
		{"a disk", real, "ext4", Disk},
		{"a link to a disk", link, "ext4", Disk},
		{"a link to a service", link, "fuse.rclone", Service},
		{"another merged folder", real, "fuse.mergerfs", Service},
		{"another file", other, "ext4", Service},
		{"not visible", filepath.Join(dir, "none"), "ext4", Service},
	} {
		mounts(tc.fstype)
		if got := branchBacking(tc.path, merged); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A link in a branch on a disk can lead to a file on a mounted service.
func TestBranchBackingFollowsTheLink(t *testing.T) {
	shm, err := os.MkdirTemp("/dev/shm", "ether-backing-")
	if err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(shm) })
	real, link := filepath.Join(shm, "film"), filepath.Join(t.TempDir(), "film")
	if err := os.WriteFile(real, []byte("film"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	merged, err := os.Stat(real)
	if err != nil {
		t.Fatal(err)
	}
	saved := mountinfoPath
	t.Cleanup(func() { mountinfoPath = saved })
	raw, err := os.ReadFile(saved)
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	found := false
	for line := range strings.Lines(string(raw)) {
		before, after, _ := strings.Cut(line, " - ")
		_, rest, _ := strings.Cut(after, " ")
		fstype := "ext4"
		if fields := strings.Fields(before); len(fields) > 4 && fields[4] == "/dev/shm" {
			fstype, found = "fuse.rclone", true
		}
		out.WriteString(before + " - " + fstype + " " + rest)
	}
	if !found {
		t.Skip("/dev/shm is no mount of its own")
	}
	mountinfoPath = filepath.Join(t.TempDir(), "mountinfo")
	if err := os.WriteFile(mountinfoPath, []byte(out.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := branchBacking(link, merged); got != Service {
		t.Errorf("%v for a file on a service behind a link on a disk", got)
	}
}

// Without the list of mounts the system only says FUSE or NFS.
func TestBackingWithoutTheMounts(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "film"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	saved := mountinfoPath
	t.Cleanup(func() { mountinfoPath = saved })
	mountinfoPath = filepath.Join(t.TempDir(), "none")
	if got := BackingOf(f); got != Service {
		t.Error(got)
	}
}

// The kernel says who serves an NFS mount, whatever name it was mounted by.
func TestNFSServerOfAMount(t *testing.T) {
	ownAddresses(t, nil, "192.0.2.5/24")
	saved := mountinfoPath
	t.Cleanup(func() { mountinfoPath = saved })
	mountinfoPath = filepath.Join(t.TempDir(), "mountinfo")
	lines := "50 1 0:50 / /cloud rw shared:9 - nfs4 localhost.:/films rw,vers=4.2,clientaddr=192.0.2.9,addr=127.0.0.1\n" +
		"51 1 0:51 / /nas rw - nfs nas:/films rw,addr=192.0.2.7,mountaddr=127.0.0.1\n" +
		"52 1 0:52 / /old rw - nfs nas:/films rw,vers=3\n" +
		"53 1 0:53 / /disk rw - ext4 /dev/sda1 rw,addr=192.0.2.7\n"
	if err := os.WriteFile(mountinfoPath, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	for dir, want := range map[string]struct {
		server  string
		backing Backing
	}{"/cloud": {"127.0.0.1", Service}, "/nas": {"192.0.2.7", Disk}, "/old": {"", Service}, "/disk": {"", Disk}} {
		mount := mountAt(dir, 0)
		if got := backingOf(mount.Type, mount.Server); mount.Server != want.server || got != want.backing {
			t.Errorf("%s: server %q, %v", dir, mount.Server, got)
		}
	}
}
