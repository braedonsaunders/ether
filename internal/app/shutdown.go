package app

import (
	"bytes"
	"context"
	"log/slog"
	"reflect"
	"runtime"
	"runtime/pprof"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/service"
	"github.com/braedonsaunders/ether/internal/startup"
)

const (
	shutdownDeadline  = 60 * time.Second
	shutdownStepLimit = 30 * time.Second
)

// shutdownProgress is owned by Serve. Cleanup stays sequential: if a join
// expires, the process must exit instead of closing resources still in use.
type shutdownProgress struct {
	mu               sync.Mutex
	log              *slog.Logger
	tracker          *startup.Tracker
	deadline         *time.Timer
	startBackupDrain func() <-chan struct{}
	backupDone       <-chan struct{}
	started          bool
	steps            []*shutdownStep
	restarting       func() bool
	terminate        func(bool)
	finished         bool
	expired          bool
}

type shutdownStep struct {
	name string
	work startup.StopWork
}

// beginLocked also covers the interval from cancellation until Run reaches
// its shutdown path, for example if a ready server is still publishing itself.
func (s *shutdownProgress) beginLocked() {
	if s.finished || s.started {
		return
	}
	s.started = true
	s.backupDone = s.startBackupDrain()
	s.tracker.Set(startup.PhaseStopping)
	if s.backupDone == nil {
		s.tracker.SetStopWork(startup.StopWork{Kind: "services"})
		s.armDeadlineLocked()
		return
	}
	s.tracker.SetStopWork(startup.StopWork{Kind: "backup"})
	go func(done <-chan struct{}) {
		<-done
		s.mu.Lock()
		defer s.mu.Unlock()
		if !s.finished && !s.expired {
			s.armDeadlineLocked()
		}
	}(s.backupDone)
}

func (s *shutdownProgress) armDeadlineLocked() {
	s.deadline = time.AfterFunc(shutdownDeadline, func() { s.expire(nil) })
}

func (s *shutdownProgress) finish() {
	s.mu.Lock()
	if s.expired {
		s.mu.Unlock()
		// The watchdog owns process termination once it commits to expiry.
		select {}
	}
	defer s.mu.Unlock()
	s.finished = true
	if s.deadline != nil {
		s.deadline.Stop()
	}
}

func (s *shutdownProgress) expire(step *shutdownStep) {
	s.mu.Lock()
	if s.finished || s.expired || (step == nil && s.deadline == nil) {
		s.mu.Unlock()
		return
	}
	var blocked []string
	active := step == nil
	for _, pending := range s.steps {
		active = active || pending == step
		blocked = append(blocked, pending.name)
	}
	if !active {
		s.mu.Unlock()
		return
	}
	s.expired = true
	if len(blocked) == 0 {
		blocked = append(blocked, "Run or shutdown finalization")
	}
	s.mu.Unlock()

	// Bound diagnostic output without skipping the selected restart path if
	// a logger or its destination stalls.
	restart := s.restarting()
	logged := make(chan struct{})
	go func() {
		defer close(logged)
		var summary bytes.Buffer
		_ = pprof.Lookup("goroutine").WriteTo(&summary, 1)
		s.log.Error("shutdown deadline exceeded", "restart", restart,
			"blocked_components", blocked, "goroutines", summary.String())
	}()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case <-logged:
	case <-timer.C:
	}
	s.terminate(restart)
}

func terminateShutdown(restart, supervisedRestart bool, restartProcess func() error, cleanServiceStop func() bool, exit func(int)) {
	if !restart {
		if !cleanServiceStop() {
			exit(0)
		}
		return
	}
	if !supervisedRestart && restartProcess() == nil {
		// Windows console restart spawned a replacement.
		exit(0)
		return
	}
	exit(service.ExitCodeRestart)
}

func (a *App) stopStep(name string, work startup.StopWork, fn func()) {
	s := a.shutdown
	if s == nil {
		fn()
		return
	}
	step := &shutdownStep{name: name, work: work}
	s.mu.Lock()
	s.beginLocked()
	s.steps = append(s.steps, step)
	s.tracker.SetStopWork(work)
	s.mu.Unlock()

	timer := time.AfterFunc(shutdownStepLimit, func() { s.expire(step) })
	defer func() {
		timer.Stop()
		s.mu.Lock()
		defer s.mu.Unlock()
		s.steps = s.steps[:len(s.steps)-1]
		if n := len(s.steps); n != 0 {
			s.tracker.SetStopWork(s.steps[n-1].work)
		}
	}()
	fn()
}

func (a *App) drainHTTP(front *frontDoor, timeout time.Duration) {
	var backupDone <-chan struct{}
	if s := a.shutdown; s != nil {
		s.mu.Lock()
		s.beginLocked()
		backupDone = s.backupDone
		s.mu.Unlock()
	} else {
		backupDone = a.backups.BeginShutdown()
	}
	var mainIdle, consoleIdle <-chan struct{}
	if backupDone != nil {
		a.stopStep("close HTTP admission", startup.StopWork{Kind: "backup"}, func() {
			mainIdle, consoleIdle = front.beginCloseGates()
		})
		<-backupDone
	}
	a.stopStep("HTTP request drain", startup.StopWork{Kind: "requests"}, func() {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		if backupDone == nil {
			front.closeGates(ctx)
			return
		}
		drainGates(ctx, mainIdle, consoleIdle)
	})
}

func (a *App) stopCloser(close func()) {
	fn := runtime.FuncForPC(reflect.ValueOf(close).Pointer())
	a.stopStep(fn.Name(), startup.StopWork{Kind: "services"}, close)
}

// shutdownCloser registers descriptive progress for a component without
// changing the caller's cleanup order or its synchronous join.
func (a *App) shutdownCloser(name, kind string, fn func()) func() {
	return func() { a.stopStep(name, startup.StopWork{Kind: kind}, fn) }
}

func (a *App) stopCluster() {
	a.stopStep("cluster leases and membership", startup.StopWork{Kind: "cluster"}, func() {
		_ = a.cluster.Close()
	})
}
