//go:build !linux && !darwin && !windows

package store

import "time"

func setUnsentTimeout(uintptr, time.Duration) error { return nil }
