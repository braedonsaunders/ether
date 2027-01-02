package plexwatch

import (
	"net/http"
	"testing"
)

// parkEpisodes holds the library check at the first episode page, after it has
// read the movies and the shows, until release is closed or the check is
// cancelled.
func parkEpisodes(t *testing.T, f *fakePMS) (parked <-chan struct{}, release func()) {
	t.Helper()
	reached, free := make(chan struct{}, 8), make(chan struct{})
	f.hold = func(r *http.Request) {
		if r.URL.Query().Get("type") != "4" {
			return
		}
		reached <- struct{}{}
		select {
		case <-free:
		case <-r.Context().Done():
		}
	}
	var released bool
	release = func() {
		if !released {
			released = true
			close(free)
		}
	}
	t.Cleanup(release)
	return reached, release
}

// Saving the switch must not wait for the library check, which takes minutes on
// a large library. The status says the check is running until it is done.
func TestStepAsideSaveAnswersWhileTheCheckRuns(t *testing.T) {
	h := newPMSHarness(t)
	f, srv := h.server("slow-check", 100, 0)
	parked, release := parkEpisodes(t, f)

	saved, err := h.svc.SetStepAside(h.ctx, srv.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if st := saved.StepAsideStatus; st == nil || st.State != StepAsideStateChecking {
		t.Fatalf("status after the save = %+v, want %q", st, StepAsideStateChecking)
	}
	<-parked

	// A reloaded page, and a second press from another one.
	for _, read := range []func() (PMSServer, error){
		func() (PMSServer, error) { return h.svc.Server(h.ctx, srv.ID) },
		func() (PMSServer, error) { return h.svc.SetStepAside(h.ctx, srv.ID, true) },
	} {
		got, err := read()
		if err != nil {
			t.Fatal(err)
		}
		if st := got.StepAsideStatus; st == nil || st.State != StepAsideStateChecking || st.Checked == 0 {
			t.Fatalf("status during the check = %+v, want %q with a count", st, StepAsideStateChecking)
		}
	}

	release()
	h.svc.checks.Wait()
	if more := len(parked); more != 0 {
		t.Fatalf("%d further checks started while one was running", more)
	}
	got, err := h.svc.Server(h.ctx, srv.ID)
	if err != nil {
		t.Fatal(err)
	}
	if st := got.StepAsideStatus; st.State != StepAsideStateComplete || st.Movies != 2 || st.Checked != 0 {
		t.Fatalf("status after the check = %+v, want a complete check with 2 movies", st)
	}
}

// Turning the switch off ends the running check and keeps nothing from it.
func TestStepAsideOffStopsTheRunningCheck(t *testing.T) {
	h := newPMSHarness(t)
	f, srv := h.server("stopped-check", 100, 0)
	parked, _ := parkEpisodes(t, f)

	if _, err := h.svc.SetStepAside(h.ctx, srv.ID, true); err != nil {
		t.Fatal(err)
	}
	<-parked
	off, err := h.svc.SetStepAside(h.ctx, srv.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	// The page is never released, so the wait ends only if the check was stopped.
	h.svc.checks.Wait()
	if off.StepAside || off.StepAsideStatus != nil || !h.svc.Held().Empty() {
		t.Fatalf("after switching off: server=%+v held=%+v", off, h.svc.Held())
	}
}

// A check that fails behind the save is reported on the status.
func TestStepAsideFailedCheckIsReported(t *testing.T) {
	h := newPMSHarness(t)
	f, srv := h.server("failed-check", 100, 0)
	f.mu.Lock()
	clear(f.tokens)
	f.mu.Unlock()

	got, err := h.stepAsideOn(srv.ID)
	if err != nil {
		t.Fatal(err)
	}
	if st := got.StepAsideStatus; st == nil || st.State != StepAsideStateFailed || got.Problem != "token" {
		t.Fatalf("status = %+v problem = %q, want a failed check for a refused token", st, got.Problem)
	}
}
