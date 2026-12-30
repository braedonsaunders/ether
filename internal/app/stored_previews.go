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
		info, err := file.Stat()
		if err != nil {
			return
		}
		if path, err = plexPreviewPath(root, file, info.Size()); err != nil {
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
	var path string
	err := a.playback.ReadOwnPreviewFile(ctx, input, func(film io.ReaderAt, size int64) (err error) {
		if path, err = plexPreviewPath(root, film, size); errors.Is(err, errNoPlexBundle) {
			err = nil
		}
		return err
	})
	return path, err
}

func plexPreviewPath(root string, film io.ReaderAt, size int64) (string, error) {
	hash, err := plexMediaHash(film, size)
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "localhost", hash[:1], hash[1:]+".bundle", "Contents", "Indexes", "index-sd.bif"), nil
}
