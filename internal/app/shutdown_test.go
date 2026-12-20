package app

import (
	"errors"
	"io"
	"log/slog"
	"reflect"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/service"
	"github.com/braedonsaunders/ether/internal/startup"
)

func TestShutdownWatchdogTermination(t *testing.T) {
	for _, tc := range []struct {
		name       string
		restart    bool
		supervised bool
		stepStuck  bool
		execErr    error
		wantExec   bool
		wantCode   int
	}{
		{name: "console restart", restart: true, wantExec: true},
		{name: "console restart failed", restart: true, wantExec: true, execErr: errors.New("exec failed"), wantCode: service.ExitCodeRestart},
		{name: "SCM restart", restart: true, supervised: true, wantCode: service.ExitCodeRestart},
		{name: "plain stop"},
		{name: "cleanup step stuck during a backup", stepStuck: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			var codes []int
			var backupDone chan struct{}
			if tc.stepStuck {
				backupDone = make(chan struct{})
				defer close(backupDone)
			}
			s := &shutdownProgress{
				log:              slog.New(slog.NewTextHandler(io.Discard, nil)),
				tracker:          startup.NewTracker("test", time.Now),
				startBackupDrain: func() <-chan struct{} { return backupDone },
				restarting:       func() bool { return tc.restart },
				terminate: func(restart bool) {
					terminateShutdown(restart, tc.supervised, func() error {
						calls = append(calls, "restart")
						return tc.execErr
					}, func() bool { return false }, func(code int) {
						calls = append(calls, "exit")
						codes = append(codes, code)
					})
				},
			}
			s.mu.Lock()
			s.beginLocked()
			var step *shutdownStep
			if tc.stepStuck {
				step = &shutdownStep{name: "blocked cleanup"}
				s.steps = append(s.steps, step)
			} else {
				s.deadline.Stop()
			}
			s.mu.Unlock()
			s.expire(step)

			wantCalls := []string{"exit"}
			if tc.wantExec {
				wantCalls = []string{"restart", "exit"}
			}
			if !reflect.DeepEqual(calls, wantCalls) || !reflect.DeepEqual(codes, []int{tc.wantCode}) {
				t.Fatalf("termination calls = %v and exit codes = %v, want %v and [%d]", calls, codes, wantCalls, tc.wantCode)
			}
		})
	}
}

func TestShutdownWaitsForRequestedBackup(t *testing.T) {
	backupDone := make(chan struct{})
	tracker := startup.NewTracker("test", time.Now)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s := &shutdownProgress{
		log:              log,
		tracker:          tracker,
		startBackupDrain: func() <-chan struct{} { return backupDone },
		restarting:       func() bool { return false },
		terminate:        func(bool) { t.Error("watchdog expired during a requested backup") },
	}
	s.mu.Lock()
	s.beginLocked()
	timer := s.deadline
	s.mu.Unlock()
	if timer != nil {
		t.Error("overall deadline armed during a requested backup")
	}
	if work := tracker.Snapshot().StopWork; work == nil || work.Kind != "backup" {
		t.Errorf("shutdown work = %+v, want backup", work)
	}
	s.expire(nil)
	s.mu.Lock()
	expired := s.expired
	s.mu.Unlock()
	if expired {
		t.Fatal("overall deadline expired while the backup was active")
	}

	a := &App{shutdown: s}
	front := newFrontDoor(tracker, log)
	drained := make(chan struct{})
	go func() {
		a.drainHTTP(front, time.Second)
		close(drained)
	}()
	select {
	case <-drained:
		t.Error("HTTP finished draining before the backup")
	default:
	}
	close(backupDone)
	select {
	case <-drained:
		s.finish()
	case <-time.After(5 * time.Second):
		t.Fatal("HTTP did not finish draining after the backup")
	}
}
