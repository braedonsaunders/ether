package core

import (
	"context"
	"os"
	"strings"
	"time"
)

// AddressSource is a film of a library folder that is read from the web address
// of the service behind the folder. It stays the folder's film for everything
// but the reading, and can go back to the folder's file once.
type AddressSource interface {
	// FileIdentity names the folder's file as it was when the play began.
	FileIdentity() FileIdentity
	// OpenFile opens the folder's file beside the play.
	OpenFile(ctx context.Context) (MediaSource, error)
	// AddressEnded reports that no other play may begin from the address: the owner
	// has changed it, or this play has left it.
	AddressEnded() bool
	// ReadsAddress reports that the film is read from the address now.
	ReadsAddress() bool
	// FolderFile is the folder's file once the film is read from there, else nil.
	// It is also nil while the file is still opening.
	FolderFile() MediaSource
	// LeaveAddress sends the play to the folder's file for good.
	LeaveAddress()
}

// ReadsAddress reports a source whose bytes come from the web address of its
// folder now.
func ReadsAddress(src MediaSource) bool {
	a, ok := src.(AddressSource)
	return ok && a.ReadsAddress()
}

// SourceNow is what src is read from at this moment. What a source can do is
// asked of this one.
func SourceNow(src MediaSource) MediaSource {
	if a, ok := src.(AddressSource); ok {
		if file := a.FolderFile(); file != nil {
			return file
		}
	}
	return src
}

type addressPatienceKey struct{}

// WithAddressPatience tells reads for a play how long the player can wait for a
// web address before the play goes on from the folder. Zero is a film that has shown
// no picture yet.
func WithAddressPatience(ctx context.Context, patience func() time.Duration) context.Context {
	return context.WithValue(ctx, addressPatienceKey{}, patience)
}

// AddressPatience is the time set by WithAddressPatience, if it was.
func AddressPatience(ctx context.Context) (time.Duration, bool) {
	patience, ok := ctx.Value(addressPatienceKey{}).(func() time.Duration)
	if !ok {
		return 0, false
	}
	return patience(), true
}

// AddressEnded reports a source that no other play may join, because it is no
// longer read from the address and not from the folder's file yet.
func AddressEnded(src MediaSource) bool {
	a, ok := src.(AddressSource)
	return ok && a.FolderFile() == nil && a.AddressEnded()
}

// InFolder calls use with the folder's file of a film that is read from an
// address, else with src itself. It is for a short look at a few places of the
// file: the file is closed afterwards.
func InFolder(ctx context.Context, src MediaSource, use func(MediaSource) error) error {
	a, ok := src.(AddressSource)
	if !ok || a.FolderFile() != nil {
		return use(SourceNow(src))
	}
	file, err := a.OpenFile(ctx)
	if err != nil {
		return err
	}
	defer file.Close()
	return use(file)
}

// ReadsOwnFile reports a release of the owner's folders that is also read from
// there, so that rules for files on a disk or mount apply.
func ReadsOwnFile(releaseID string, src MediaSource) bool {
	return strings.HasPrefix(releaseID, "local:") && !ReadsAddress(src)
}

// FileIdentity tells versions of a file in a folder apart.
type FileIdentity struct {
	Device, Inode uint64
	Size, MtimeNS int64
}

// OpenedFileIdentity is the identity of an open file that is still the one at
// path.
func OpenedFileIdentity(f *os.File, path string) (FileIdentity, bool) {
	return localFileIdentity(f, path)
}

type folderOnlyKey struct{}

// WithFolderOnly opens a film of a library folder from the folder itself, also
// if the folder has a web address.
func WithFolderOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, folderOnlyKey{}, true)
}

// JoinsSource reports whether work may share src with a play that has it open. Work
// that asked for the folder (WithFolderOnly) doesn't share a film from its address.
func JoinsSource(ctx context.Context, src MediaSource) bool {
	_, address := src.(AddressSource)
	return !address || ctx.Value(folderOnlyKey{}) != true
}

// FolderOnly reports work that never uses the web address of a folder: what was
// asked to (WithFolderOnly), and work that no viewer waits for.
func FolderOnly(ctx context.Context) bool {
	return ctx.Value(folderOnlyKey{}) == true || IsBackgroundCheck(ctx) || IsBackgroundAnalysis(ctx) || IsUnattendedMedia(ctx)
}
