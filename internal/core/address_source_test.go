package core

import (
	"context"
	"testing"
)

type addressFilm struct {
	MediaSource
	there  bool // the folder's file
	back   bool // and the film is read from it
	ended  bool
	file   FileIdentity
	closed *int
}

func (f addressFilm) ReleaseID() string          { return "local:1" }
func (f addressFilm) FileIdentity() FileIdentity { return f.file }
func (f addressFilm) AddressEnded() bool         { return f.ended }
func (f addressFilm) LeaveAddress()              {}
func (f addressFilm) ReadsAddress() bool         { return !f.back }
func (f addressFilm) FolderFile() MediaSource {
	if f.back {
		return folderFile{}
	}
	return nil
}
func (f addressFilm) OpenFile(context.Context) (MediaSource, error) {
	if f.there {
		return folderFile{closed: f.closed}, nil
	}
	return nil, ErrNotAvailable
}

type folderFile struct {
	MediaSource
	closed *int
}

func (f folderFile) Close() error { *f.closed++; return nil }

func TestInFolderLooksAtTheFile(t *testing.T) {
	closed := 0
	if err := InFolder(t.Context(), addressFilm{there: true, closed: &closed}, func(src MediaSource) error {
		if _, ok := src.(folderFile); !ok || closed != 0 {
			t.Errorf("looks at %T, closed %d times", src, closed)
		}
		return nil
	}); err != nil || closed != 1 {
		t.Errorf("%v, closed %d times", err, closed)
	}
	looked := false
	if err := InFolder(t.Context(), addressFilm{}, func(MediaSource) error { looked = true; return nil }); err == nil || looked {
		t.Error("looked at a file that doesn't open")
	}
	if err := InFolder(t.Context(), folderFile{}, func(src MediaSource) error {
		_, looked = src.(folderFile)
		return nil
	}); err != nil || !looked {
		t.Errorf("a file by itself: %v", err)
	}
}

func TestSourceNow(t *testing.T) {
	if _, ok := SourceNow(addressFilm{}).(addressFilm); !ok {
		t.Error("a film from the address is another source")
	}
	if _, ok := SourceNow(addressFilm{back: true}).(folderFile); !ok {
		t.Error("a film that went back is not the folder's file")
	}
	if SourceNow(nil) != nil {
		t.Error("a source from nothing")
	}
	if !AddressEnded(addressFilm{ended: true}) || AddressEnded(addressFilm{ended: true, back: true}) {
		t.Error("only a film that is still read from the address ends with it")
	}
}

func TestReadsOwnFileGoesByTheSource(t *testing.T) {
	for _, tc := range []struct {
		id   string
		src  MediaSource
		want bool
	}{
		{"local:1", nil, true},
		{"local:1", addressFilm{}, false},
		{"local:1", addressFilm{back: true}, true},
		{"local:1", folderFile{}, true},
		{"usenet:1", nil, false},
	} {
		if got := ReadsOwnFile(tc.id, tc.src); got != tc.want {
			t.Errorf("%s from %#v: %v, want %v", tc.id, tc.src, got, tc.want)
		}
	}
}

func TestAddressFilmRevisionIsTheFiles(t *testing.T) {
	revision := func(file FileIdentity) string {
		return SourceRevision(&PlaySession{Key: 9, Source: addressFilm{file: file}})
	}
	one := revision(FileIdentity{Device: 1, Inode: 2, Size: 3, MtimeNS: 4})
	if one == "" || one != revision(FileIdentity{Device: 1, Inode: 2, Size: 3, MtimeNS: 4}) || one == revision(FileIdentity{Device: 1, Inode: 2, Size: 3, MtimeNS: 5}) {
		t.Errorf("revision %q", one)
	}
}

func TestFolderOnly(t *testing.T) {
	ctx := context.Background()
	if FolderOnly(ctx) || FolderOnly(WithExplicitPlay(ctx)) {
		t.Error("a play may not use the address")
	}
	for name, ctx := range map[string]context.Context{
		"asked for": WithFolderOnly(ctx), "check": WithBackgroundBudget(ctx, nil),
		"analysis": WithBackgroundAnalysis(ctx), "nobody waits": WithUnattendedMedia(ctx),
	} {
		if !FolderOnly(ctx) {
			t.Errorf("%s: uses the address", name)
		}
	}
}
