package store

import (
	"time"

	"golang.org/x/sys/windows"
)

const tcpMaxRT = 5 // TCP_MAXRT, in seconds

func setUnsentTimeout(fd uintptr, d time.Duration) error {
	return windows.SetsockoptInt(windows.Handle(fd), windows.IPPROTO_TCP, tcpMaxRT, int(d.Seconds()))
}
