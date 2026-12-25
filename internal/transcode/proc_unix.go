//go:build !windows

package transcode

import (
	"bytes"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"syscall"
)

func hideWindow(*exec.Cmd) {}

func suspend(p *os.Process) error { return p.Signal(syscall.SIGSTOP) }

func resume(p *os.Process) error { return p.Signal(syscall.SIGCONT) }

// killEncoderGroup kills an encoder and what it started, as its guardian does.
func killEncoderGroup(pid int) { _ = syscall.Kill(-pid, syscall.SIGKILL) }

// encoderLives reports whether a program that was killed still holds what it had. One that
// only waits for its parent to take note does not: in a container nobody may do that.
func encoderLives(pid int) bool {
	if pid <= 0 || syscall.Kill(pid, 0) != nil {
		return false
	}
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return runtime.GOOS != "linux"
	}
	// The name before the state is in brackets and may hold any character.
	after := stat[bytes.LastIndexByte(stat, ')')+1:]
	return !bytes.HasPrefix(after, []byte(" Z")) && !bytes.HasPrefix(after, []byte(" X"))
}
