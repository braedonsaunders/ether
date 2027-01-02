package transcode

import (
	"testing"
	"time"
)

func TestPreviewEvictionCountsFramesWaitingForDisk(t *testing.T) {
	tstore := NewThumbnails(ThumbOptions{MaxBytes: 100})
	defer tstore.Close()
	tstore.mu.Lock()
	defer tstore.mu.Unlock()
	old := tstore.entryLocked("older")
	old.bytes = 70
	old.ahead.unsaved = time.Now()
	active := tstore.entryLocked("active")
	active.bytes = 25

	const incoming = 20
	admitted := tstore.reservePreviewBytesLocked("active", incoming)
	var retained int64
	for _, entries := range []map[string]*thumbEntry{tstore.entries, tstore.ahead.parting} {
		for _, entry := range entries {
			retained += entry.bytes
		}
	}
	if admitted {
		retained += incoming
	}
	if retained > tstore.maxBytes {
		t.Errorf("retained %d bytes with %d-byte cap (admitted=%v)", retained, tstore.maxBytes, admitted)
	}
}

func TestPreviewEvictionKeepsBytesOwnedByAnActiveSave(t *testing.T) {
	tstore := NewThumbnails(ThumbOptions{MaxBytes: 100})
	defer tstore.Close()
	tstore.mu.Lock()
	defer tstore.mu.Unlock()
	tstore.entryLocked("active").bytes = 25
	saving := &thumbEntry{bytes: 70}
	tstore.ahead.parting["saving"], tstore.ahead.key = saving, "saving"
	if tstore.reservePreviewBytesLocked("active", 20) || tstore.ahead.parting["saving"] != saving {
		t.Fatal("preview admitted by dropping bytes still owned by an active save")
	}
}
