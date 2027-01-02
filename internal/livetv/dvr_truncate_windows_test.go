package livetv

import (
	"errors"
	"os"
	"testing"

	"github.com/braedonsaunders/ether/internal/livetv/dvr"
)

func TestDVRWindowsTrimChecksLeaseAfterReopen(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	const path = "recording.partial"
	file, err := root.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := file.WriteString("saved|abandoned|"); err != nil {
		t.Fatal(err)
	}
	checks := 0
	appendFile := dvrAppend{dvrAppendFile: file, check: func() error {
		checks++
		if checks == 2 {
			return dvr.ErrLeaseLost
		}
		return nil
	}}
	if err := appendFile.Truncate(6); !errors.Is(err, dvr.ErrLeaseLost) {
		t.Fatalf("trim after losing the lease: %v", err)
	}
	if got, err := root.ReadFile(path); err != nil || string(got) != "saved|abandoned|" {
		t.Fatalf("bytes after losing the lease: %q, %v", got, err)
	}
	appendFile.check = nil
	if err := appendFile.Truncate(6); err != nil {
		t.Fatal(err)
	}
	if _, err := appendFile.Write([]byte("resumed|")); err != nil {
		t.Fatal(err)
	}
	if got, err := root.ReadFile(path); err != nil || string(got) != "saved|resumed|" {
		t.Fatalf("bytes after resuming: %q, %v", got, err)
	}
}
