package core

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strings"
)

// ErrSourceChanged signals an absent or different source revision.
var ErrSourceChanged = errors.New("playback: source revision changed")

// PlaybackFileError identifies a deterministic error opening or copying a file.
type PlaybackFileError struct{ Cause error }

func (e *PlaybackFileError) Error() string { return e.Cause.Error() }
func (e *PlaybackFileError) Unwrap() error { return e.Cause }

// LocalFileSource exposes the opened file for change detection. The path and
// inode must still identify the same regular file when a revision is checked.
type LocalFileSource interface{ LocalFile() *os.File }

// LocalPreviewSource has a second handle on its file for previews that nobody
// waits for. A read elsewhere through the play's own handle would spoil the
// system's read-ahead, and in a mounted service move the stream. The first call
// opens it, which can hang with a mount. One call at a time, and none after
// Close, which closes this handle too.
type LocalPreviewSource interface {
	LocalFileSource
	LocalPreviewFile() (*os.File, error)
}

// localFileIdentity is change detection, not a content hash or a claim that
// a file cannot be modified. Missing platform file IDs fail closed.
func localFileIdentity(f *os.File, path string) (FileIdentity, bool) {
	if f == nil {
		return FileIdentity{}, false
	}
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() {
		return FileIdentity{}, false
	}
	if path == "" {
		path = f.Name()
	}
	current, err := os.Stat(path)
	if err != nil || !current.Mode().IsRegular() || !os.SameFile(opened, current) || opened.Size() != current.Size() || !opened.ModTime().Equal(current.ModTime()) {
		return FileIdentity{}, false
	}
	dev, ino, ok := OpenFileID(f, opened)
	if !ok {
		return FileIdentity{}, false
	}
	return FileIdentity{dev, ino, opened.Size(), opened.ModTime().UnixNano()}, true
}

// OpenFileID returns the device and inode (or Windows volume and file index) of
// an open file. info must be the result of Stat on that file.
func OpenFileID(f *os.File, info os.FileInfo) (device, inode uint64, ok bool) {
	return platformFileIdentity(f, info)
}

func ownFileRevision(key RatingKey, id string, file FileIdentity) string {
	data, _ := json.Marshal(struct {
		Key  RatingKey
		ID   string
		File any
	}{key, id, file})
	sum := sha256.Sum256(data)
	return "src-" + hex.EncodeToString(sum[:16])
}

// SourceRevision identifies a release/file without exposing its name or
// upstream identifiers. Local revisions detect filesystem changes; they do
// not claim content immutability. Unsupported or unknown sources are empty.
func SourceRevision(s *PlaySession) string {
	if s == nil || s.Source == nil {
		return ""
	}
	id := s.Source.ReleaseID()
	if id == "" {
		return ""
	}
	if film, ok := s.Source.(AddressSource); ok {
		return ownFileRevision(s.Key, id, film.FileIdentity())
	}
	if local, ok := s.Source.(LocalFileSource); ok {
		var path string
		if named, ok := s.Source.(interface{ LocalFilePath() string }); ok {
			path = named.LocalFilePath()
		}
		identity, valid := localFileIdentity(local.LocalFile(), path)
		if !valid {
			return ""
		}
		return ownFileRevision(s.Key, id, identity)
	}
	if strings.HasPrefix(id, "local:") {
		return ""
	}
	name, size := s.Source.Name(), s.Source.Size()
	if name == "" || size <= 0 {
		return ""
	}
	data, _ := json.Marshal(struct {
		Key      RatingKey
		ID, Name string
		Size     int64
	}{s.Key, id, name, size})
	sum := sha256.Sum256(data)
	return "src-" + hex.EncodeToString(sum[:16])
}
