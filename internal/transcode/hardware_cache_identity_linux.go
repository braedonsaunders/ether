package transcode

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

func hardwareHostIdentity() ([]string, error) {
	var uname unix.Utsname
	if err := unix.Uname(&uname); err != nil {
		return nil, err
	}
	facts := []string{unix.ByteSliceToString(uname.Release[:]), unix.ByteSliceToString(uname.Version[:])}
	for _, pattern := range []string{"/dev/dri/renderD*", "/dev/nvidia[0-9]*", "/dev/nvidiactl", "/dev/nvidia-uvm", "/dev/dxg"} {
		nodes, err := filepath.Glob(pattern)
		if err != nil {
			return nil, err
		}
		for _, path := range nodes {
			st, err := os.Stat(path)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			dev, err := os.OpenFile(path, os.O_RDWR|syscall.O_NONBLOCK, 0)
			if err == nil {
				_ = dev.Close()
			}
			var errno syscall.Errno
			_ = errors.As(err, &errno)
			stat := st.Sys().(*syscall.Stat_t)
			facts = append(facts, fmt.Sprintf("%s:%d:%d:%d:%d", path, stat.Rdev, stat.Uid, st.Mode(), errno))
			if strings.HasPrefix(path, "/dev/dri/") {
				driver, _ := os.Readlink(filepath.Join(sysfsDRM, filepath.Base(path), "device", "driver"))
				facts = append(facts, driver,
					drmDeviceAttribute(path, "vendor"), drmDeviceAttribute(path, "device"),
					drmDeviceAttribute(path, "subsystem_vendor"), drmDeviceAttribute(path, "subsystem_device"),
					drmDeviceAttribute(path, "revision"), drmDeviceAttribute(path, amdVCNMajorAttribute))
			}
		}
	}
	for _, pattern := range []string{
		"/etc/os-release",
		"/proc/driver/nvidia/version", "/proc/driver/nvidia/gpus/*/information",
		"/sys/module/amdgpu/srcversion", "/sys/module/i915/srcversion", "/sys/module/xe/srcversion",
		"/sys/module/nouveau/srcversion", "/sys/module/nvidia/srcversion",
	} {
		paths, _ := filepath.Glob(pattern)
		for _, path := range paths {
			if data, err := os.ReadFile(path); err == nil {
				facts = append(facts, path+":"+strings.TrimSpace(string(data)))
			}
		}
	}
	return facts, nil
}
