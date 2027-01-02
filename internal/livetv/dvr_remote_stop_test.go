package livetv

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
)

func TestDVRStopOnAnotherServer(t *testing.T) {
	mockDVRFreeSpace(t)
	for _, name := range []string{"owner", "viewer", "local", "contender"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			now, advance := dvrTestClock()
			owner := &core.User{ID: 1, IsOwner: true}
			opts := Options{Now: now, Node: "worker", Clustered: func() bool { return true }, InputUser: func(context.Context) (*core.User, error) { return owner, nil }}
			worker := testDVRViewerService(t, opts)
			opts.DB, opts.Node = worker.o.DB, "entry"
			opts.StopRecording = func(ctx context.Context, recorder, job, generation string) error {
				if recorder != worker.RecorderTag() || worker.StopHeldRecording(job, "stale") || !worker.StopHeldRecording(job, generation) {
					t.Error("wrong recorder or generation")
					return ErrDVRRecordingElsewhere
				}
				return nil
			}
			entry := testDVRViewerService(t, opts)
			d := worker.recorder
			j, err := d.store.ScheduleOnce(ctx, owner.ID, dvr.Programme{ID: "show", ChannelID: "live", Title: "Show", Start: now().Add(10 * time.Second), End: now().Add(time.Minute)}, 0, 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			// A scheduler registers its attempt before the lease transaction.
			// Stop must still reach the other server if that one wins.
			if name == "contender" {
				e := entry.recorder
				e.mu.Lock()
				e.active[j.ID] = &dvrRecorder{d: e, job: j}
				e.mu.Unlock()
				defer func() { e.mu.Lock(); delete(e.active, j.ID); e.mu.Unlock() }()
			}
			rec := &dvrRecorder{d: d, job: j, waitFor: advance}
			defer claimDVRFixture(t, rec)()
			d.mu.Lock()
			d.active[j.ID] = rec
			d.mu.Unlock()
			defer func() { d.mu.Lock(); delete(d.active, j.ID); d.mu.Unlock() }()
			d.tune = func(context.Context, *core.User, string, core.ClientCaps, string) (SessionInfo, error) {
				if _, err := entry.DVRCancelJob(ctx, &core.User{ID: 3, IsOwner: true, Delegated: true}, j.ID); !errors.Is(err, ErrDVRNotAllowed) || rec.stopRequested() {
					t.Error("delegated stop accepted", err)
				}
				if name == "viewer" {
					if _, err := entry.DVRCancelJob(ctx, owner, j.ID); err != nil {
						t.Error(err)
					}
				} else {
					s := entry
					if name == "local" {
						s = worker
					}
					w := httptest.NewRecorder()
					s.Handler().ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodDelete, "/dvr/jobs/"+j.ID, nil))
					if w.Code != http.StatusOK {
						t.Errorf("DELETE returned %d %s", w.Code, w.Body.String())
					}
				}
				if !rec.stopRequested() {
					t.Error("stop missed the recorder")
					rec.requestStop()
				}
				return SessionInfo{}, context.Canceled
			}
			rec.run(ctx)
			got, err := d.store.Job(ctx, j.ID)
			if err != nil || got.Status != dvr.JobCancelled || got.Reason != dvr.ReasonCancelled || got.RecordingID != "" {
				t.Errorf("zero-byte stop: %s %q %v", got.Status, got.Reason, err)
			}
		})
	}
}
