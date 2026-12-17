package store

import (
	"context"
	"os"

	"golang.org/x/sys/unix"
)

func cloneDatabaseFile(_ context.Context, src *os.File, tmp string, _ int64) error {
	return unix.Clonefile(src.Name(), tmp, 0)
}
