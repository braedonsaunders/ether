package app

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
)

const plexHashBlock = 64 << 10

var errNoPlexBundle = errors.New("file is too small for a preview bundle")

// plexMediaHash is the name Plex gives a media file's bundle: the file size
// and the SHA-1 of its first and last 64 KiB, hashed together.
func plexMediaHash(r io.ReaderAt, size int64) (string, error) {
	if size < plexHashBlock {
		return "", errNoPlexBundle
	}
	signature := strconv.FormatInt(size, 10)
	block := make([]byte, plexHashBlock)
	for _, at := range []int64{0, size - plexHashBlock} {
		if _, err := io.ReadFull(io.NewSectionReader(r, at, plexHashBlock), block); err != nil {
			return "", err
		}
		sum := sha1.Sum(block)
		signature += hex.EncodeToString(sum[:])
	}
	sum := sha1.Sum([]byte(signature))
	return hex.EncodeToString(sum[:]), nil
}

// storedPreview finds the preview index a Plex server, or a tool that writes
// into its Media folder, already made for the local file behind input.
func (a *App) storedPreview(input string) string {
	root := a.cfg.Read().Transcode.PlexMediaDir
	if root == "" {
		return ""
	}
	var path string
	a.playback.WithLocalFile(input, func(file *os.File) {
		var err error
		if path, err = plexPreviewPath(root, file); err != nil {
			a.log.Debug("stored seek previews unavailable", "err", err)
		}
	})
	return path
}

// storedPreviewAhead asks the same for a preview that nobody waits for.
func (a *App) storedPreviewAhead(ctx context.Context, input string) (string, error) {
	root := a.cfg.Read().Transcode.PlexMediaDir
	if root == "" {
		return "", nil
	}
	found := make(chan string, 1) // the work can go on after the caller has left
	err := a.playback.WithOwnPreviewFile(ctx, input, func(file *os.File) error {
		path, err := plexPreviewPath(root, file)
		if errors.Is(err, errNoPlexBundle) {
			err = nil
		}
		found <- path
		return err
	})
	if err != nil {
		return "", err
	}
	return <-found, nil
}

func plexPreviewPath(root string, file *os.File) (string, error) {
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	hash, err := plexMediaHash(file, info.Size())
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "localhost", hash[:1], hash[1:]+".bundle", "Contents", "Indexes", "index-sd.bif"), nil
}
