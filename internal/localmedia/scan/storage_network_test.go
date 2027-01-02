package scan

import "testing"

// The values are the ones Windows reports: the drive type and the file system
// name of the volume. An rclone mount is a fixed disk (3) to Windows.
func TestWindowsNetworkVolume(t *testing.T) {
	const removable, fixed, remote, cdrom = 2, 3, 4, 5
	for _, tc := range []struct {
		driveType  uint32
		fileSystem string
		network    bool
	}{
		{fixed, "FUSE-rclone", true},
		{fixed, "FUSE-sshfs", true},
		{fixed, "FUSE", true},
		{remote, "FUSE-rclone", true},
		{remote, "NTFS", true},
		{remote, "", true},
		{fixed, "NTFS", false},
		{fixed, "ReFS", false},
		{fixed, "exFAT", false},
		{removable, "FAT32", false},
		{removable, "exFAT", false},
		{removable, "NTFS", false},
		{cdrom, "UDF", false},
		{fixed, "", false},
	} {
		if got := windowsNetworkVolume(tc.driveType, tc.fileSystem); got != tc.network {
			t.Errorf("drive type %d, file system %q: network %v, want %v", tc.driveType, tc.fileSystem, got, tc.network)
		}
	}
}
