package livetv

import (
	"os"
	"syscall"

	"golang.org/x/sys/windows"
)

var reopenDVRFile = windows.NewLazySystemDLL("kernel32.dll").NewProc("ReOpenFile")

func truncateDVRFile(file *os.File, size int64, step dvrFileStep) error {
	// Windows append handles lack FILE_WRITE_DATA. Reopen the same object
	// with write access and keep the original handle for atomic appends.
	conn, err := file.SyscallConn()
	if err != nil {
		return err
	}
	var handle uintptr
	if err := step(func() error {
		var openErr error
		if err := conn.Control(func(fd uintptr) {
			h, _, err := reopenDVRFile.Call(fd, windows.FILE_WRITE_DATA,
				windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, 0)
			handle = h
			if h == uintptr(windows.InvalidHandle) {
				openErr = &os.PathError{Op: "reopen", Path: file.Name(), Err: err}
			}
		}); err != nil {
			return err
		}
		return openErr
	}); err != nil {
		return err
	}
	defer windows.CloseHandle(windows.Handle(handle))
	// The reopen can wait on a share. Check the lease again before trimming.
	return step(func() error {
		if err := syscall.Ftruncate(syscall.Handle(handle), size); err != nil {
			return &os.PathError{Op: "truncate", Path: file.Name(), Err: err}
		}
		return nil
	})
}
