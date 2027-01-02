//go:build !windows

package livetv

import "os"

func truncateDVRFile(file *os.File, size int64, step dvrFileStep) error {
	return step(func() error { return file.Truncate(size) })
}
