//go:build !windows

package datafs

import (
	"os"
	"syscall"
)

// SameVolume reports whether two existing paths draw from the same filesystem.
func SameVolume(a, b string) bool {
	left, err := os.Stat(a)
	if err != nil {
		return false
	}
	right, err := os.Stat(b)
	if err != nil {
		return false
	}
	x, xok := left.Sys().(*syscall.Stat_t)
	y, yok := right.Sys().(*syscall.Stat_t)
	return xok && yok && x.Dev == y.Dev
}
