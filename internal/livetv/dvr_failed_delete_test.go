package livetv

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/braedonsaunders/ether/internal/livetv/dvr"
)

func TestDeleteFailedRecording(t *testing.T) {
	s := testDVRViewerService(t, Options{})
	d := s.recorder
	rec := dvr.Recording{UserID: 1, Status: dvr.JobFailed, Path: filepath.Join(d.settings().Dir, "failed.ts"), SizeBytes: 4}
	path := rec.Path + dvrPartialSuffix
	if err := os.WriteFile(path, []byte("part"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := d.store.SaveRecording(t.Context(), &rec); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/dvr/recordings/"+rec.ID, nil))
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("failed partial remained", err)
	}
}

// A queued unlink from an older server must stay pending on an empty disk.
func TestPeerDeferredUnlink(t *testing.T) {
	ctx := t.Context()
	dir, elsewhere := t.TempDir(), t.TempDir()
	s := testService(t, Options{DVR: func() DVRSettings { return DVRSettings{Dir: dir, PeerFiles: true} }})
	other := testService(t, Options{DB: s.o.DB, DVR: func() DVRSettings { return DVRSettings{Dir: elsewhere, PeerFiles: true} }})
	path := filepath.Join(dir, "episode.ts")
	if err := os.WriteFile(path, []byte("part"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.o.DB.ExecContext(ctx, "INSERT INTO livetv_dvr_removals(id,path,size_bytes,retry_ms) VALUES('old',?,4,0)", path); err != nil {
		t.Fatal(err)
	}
	for _, peer := range []*Service{other, s} {
		if err := peer.recorder.retryRecordingRemovals(ctx, nil); err != nil {
			t.Fatal(err)
		}
		pending, err := s.recorder.store.PendingRecordingRemovals(ctx)
		if err != nil || (len(pending) == 1) != (peer == other) {
			t.Fatal("pending", pending, err)
		}
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func TestPeerRecordingUnlinkOnReturn(t *testing.T) {
	for _, missing := range []bool{false, true} {
		ctx := t.Context()
		dir := t.TempDir()
		settings := func() DVRSettings { return DVRSettings{Dir: dir, PeerFiles: true} }
		s := testService(t, Options{Node: "writer", DVR: settings})
		other := testService(t, Options{DB: s.o.DB, Node: "other", DVR: settings, RemoveRemoteRecording: func(context.Context, dvr.Recording, bool, *dvr.RetentionPolicy) error { return os.ErrPermission }})
		rec := dvr.Recording{Writer: "writer", UserID: 1, Path: filepath.Join(dir, "recording.ts"), Status: dvr.JobCompleted, SizeBytes: 4}
		if !missing {
			if err := os.WriteFile(rec.Path, []byte("part"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		st := s.recorder.store
		if err := st.SaveRecording(ctx, &rec); err != nil {
			t.Fatal(err)
		}
		// An unlink failure must leave work for the writer alone.
		if err := other.recorder.removeRecording(ctx, dir, rec, "owner delete", true, nil); err != nil {
			t.Fatal(err)
		}
		for _, peer := range []*Service{other, s} {
			if err := peer.recorder.retryRecordingRemovals(ctx, nil); err != nil {
				t.Fatal(err)
			}
			var count int
			if err := s.o.DB.QueryRowContext(ctx, "SELECT count(*) FROM livetv_dvr_removals").Scan(&count); err != nil || (count == 1) != (peer == other) {
				t.Fatal(count, err)
			}
			if _, err := os.Stat(rec.Path); os.IsNotExist(err) != (peer == s || missing) {
				t.Fatal(err)
			}
		}
	}
}
