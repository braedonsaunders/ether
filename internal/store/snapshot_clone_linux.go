package store

import (
	"context"
	"os"

	"golang.org/x/sys/unix"
)

func cloneDatabaseFile(ctx context.Context, src *os.File, tmp string, size int64) error {
	dst, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer dst.Close()
	in, out := int(src.Fd()), int(dst.Fd())
	err = unix.IoctlFileClone(out, in)
	if err == nil {
		return nil
	}
	// Some OpenZFS versions expose block cloning through copy_file_range
	// only. On other filesystems that call may silently do a full byte copy.
	info, statErr := sqliteFilesystem(src.Name())
	if statErr != nil || info.Type != "zfs" {
		return err
	}
	for size > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := unix.CopyFileRange(in, nil, out, nil, int(min(size, 1<<30)), 0)
		if err != nil {
			return err
		}
		if n == 0 {
			return unix.EIO
		}
		size -= int64(n)
	}
	return nil
}
