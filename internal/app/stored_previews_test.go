package app

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestPlexMediaHash(t *testing.T) {
	data := make([]byte, 3*plexHashBlock)
	for i := range data {
		data[i] = byte(i / 1000)
	}
	// size + hex(sha1(first 64 KiB)) + hex(sha1(last 64 KiB)), hashed again.
	got, err := plexMediaHash(bytes.NewReader(data), int64(len(data)))
	if err != nil || got != "099bc06aece676e56b8ab6b3c74f797599f864c0" {
		t.Fatalf("hash = %q, %v", got, err)
	}
	data[len(data)/2]++ // between the two blocks
	if same, _ := plexMediaHash(bytes.NewReader(data), int64(len(data))); same != got {
		t.Fatal("bytes outside the sampled blocks changed the hash")
	}
	if _, err := plexMediaHash(bytes.NewReader(data[:100]), 100); err == nil {
		t.Fatal("a file smaller than one block was hashed")
	}
}

// A film too small for a bundle is told apart from one that can't be read:
// only the second ends thumbnails ahead of time for the play.
func TestPlexPreviewPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "film")
	if err := os.WriteFile(path, make([]byte, 3*plexHashBlock), 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	hash, _ := plexMediaHash(file, 3*plexHashBlock)
	want := filepath.Join("plex", "localhost", hash[:1], hash[1:]+".bundle", "Contents", "Indexes", "index-sd.bif")
	if got, err := plexPreviewPath("plex", file); err != nil || got != want {
		t.Errorf("%q, %v", got, err)
	}
	if err := os.Truncate(path, 100); err != nil {
		t.Fatal(err)
	}
	if _, err := plexPreviewPath("plex", file); !errors.Is(err, errNoPlexBundle) {
		t.Errorf("a small file: %v", err)
	}
}
