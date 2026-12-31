package datafs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The type of the mount holding a folder comes from mountinfo: the longest
// containing mount wins and escaped paths decode (#259). Names classify
// before the magic, so a FUSE network mount is not mistaken for fuseblk.
func TestMountTypeAndClass(t *testing.T) {
	info := filepath.Join(t.TempDir(), "mountinfo")
	lines := strings.Join([]string{
		"21 1 0:19 / / rw,relatime - overlay overlay rw",
		"300 21 0:58 /appdata/ether/config /config rw,nosuid - fuse.shfs shfs rw,user_id=0",
		"301 21 0:59 / /media\\040files rw - nfs4 nas:/media rw",
		"302 300 8:1 / /config/local rw - xfs /dev/nvme0n1p1 rw",
		"303 21 0:62 /Movies\\040HD /movies rw - cifs //nas/library\\040one rw",
		"304 303 0:63 / /movies rw - cifs //nas/library-two rw",
	}, "\n") + "\n"
	if err := os.WriteFile(info, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	saved := mountinfoPath
	mountinfoPath = info
	t.Cleanup(func() { mountinfoPath = saved })

	for dir, want := range map[string]string{
		"/config/playback":     "fuse.shfs",
		"/config":              "fuse.shfs",
		"/config/local/x":      "xfs",
		"/media files/movies":  "nfs4",
		"/configuration/other": "overlay",
	} {
		if got := mountType(dir); got != want {
			t.Errorf("%s: type %q, want %q", dir, got, want)
		}
	}
	want := Mount{Type: "cifs", Source: "//nas/library one", Root: "/Movies HD", Point: "/movies"}
	if got := mountAt("/movies", 303); got != want {
		t.Errorf("open mount: %+v, want %+v", got, want)
	}
	if got := mountAt("/movies", 0); got.Source != "//nas/library-two" {
		t.Errorf("visible mount: %+v", got)
	}
	for path, service := range map[string]string{
		"/movies/a/b.mkv":     "/movies",
		"/media files/x.mkv":  "/media files",
		"/config/playback":    "",
		"/config/local/x.mkv": "",
		"/elsewhere/x.mkv":    "",
	} {
		if m := MountOf(path); m.Service() != (service != "") || service != "" && m.Point != service {
			t.Errorf("%s: mount %+v, want the service's at %q", path, m, service)
		}
	}
	for kind, service := range map[string]bool{
		"fuse.rclone": true, "fuse": true, "nfs4": true, "fuse.mergerfs": false, "fuse.grpcfuse": false, "fuse.osxfs": false, "ext4": false,
	} {
		if got := (Mount{Type: kind, Point: "/films"}).Service(); got != service {
			t.Errorf("%s: a service's mount %v, want %v", kind, got, service)
		}
	}
	const fuse = 0x65735546
	for _, tc := range []struct {
		name  string
		magic uint64
		want  Class
	}{
		{"f2fs", 0xf2f52010, Local},
		{"fuseblk", fuse, Unknown},
		{"fuse.sshfs", fuse, Network},
		{"virtiofs", fuse, Unknown},
		{"9p", 0x01021997, Unknown},
		{"nfs4", 0x6969, Network},
		{"", 0xca451a4e, Local},
		{"", 0x6969, Network},
		{"", fuse, Unknown},
	} {
		if got := classify(tc.name, tc.magic); got != tc.want {
			t.Errorf("classify(%q, %#x) = %v, want %v", tc.name, tc.magic, got, tc.want)
		}
	}
	if got := displayName("", 0x12345678); got != "unrecognised filesystem 0x12345678" {
		t.Errorf("unnamed type: %q", got)
	}
}
