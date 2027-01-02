package transcode

import (
	"errors"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"time"
)

const (
	killedRestarts = 2 // in killedWindow; after that the film goes the way of a failed source
	killedWindow   = 2 * time.Minute
	killedRest     = time.Second // before the second one: a machine short of memory needs a moment
)

// killedFromOutside reports a converter that was killed, as a machine short of memory does
// with what uses most. That says nothing about the film or the graphics card. A converter
// that crashes ends by another signal.
func killedFromOutside(err error) bool {
	signal := endedBySignal(err)
	return signal == syscall.SIGKILL || signal == syscall.SIGTERM
}

// endedWithoutAWord reports a converter that made pieces and then ended with an error it
// says nothing about. ffmpeg always says why it gives up, so this one was killed or fell
// over. Windows has no signals: there a killed one only leaves an exit code. A warning is
// no reason, and what a driver prints is none either, unless it says that the card is gone.
func (r *run) endedWithoutAWord(err error) bool {
	var exit *exec.ExitError
	if r.produced == 0 || !errors.As(err, &exit) {
		return false
	}
	said := strings.TrimSpace(r.stderr.String())
	return said == "" || r.levels && !r.gaveReason.Load() && !(hardwareInitCheck{device: true}).failed(said)
}

// dividedByZero reports a converter that crashed so. ffmpeg's DASH writer does on Intel and
// AMD processors when a run has no picture at all: it divides by the picture's length.
func dividedByZero(err error) bool { return endedBySignal(err) == syscall.SIGFPE }

// endedBySignal returns the signal that ended a converter, or one that doesn't exist.
func endedBySignal(err error) syscall.Signal {
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ProcessState == nil {
		return -1
	}
	// The guardian reports the converter's signal as shells do. It can be hit itself, too.
	signal := syscall.Signal(exit.ExitCode() - 128)
	if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		signal = status.Signal()
	}
	return signal
}

// restartKilledLocked starts a killed converter again on the same copy, at the first
// segment that is missing. A run that Ether ended itself never gets here as killed: it is
// stalled, stopped, or has its own reason.
func (s *Session) restartKilledLocked(r *run, err error) bool {
	now := time.Now()
	// The pieces of a measured archive and of a relayed copy can't be begun again at a
	// segment: a scene would come twice, or at the wrong place.
	if s.cur != r || s.liveInput || s.archiveInput || s.measuredArchive || r.spec.RelayCopyStream || s.inputFailed || s.handoff != nil || r.stalled ||
		r.hardwareFailure != "" || r.decodeFallback != "" || !killedFromOutside(err) && !r.endedWithoutAWord(err) || s.clientGoneLocked(now) {
		return false
	}
	kept := recentKills(s.killedAt, now)
	s.killedAt = kept
	if len(kept) >= killedRestarts {
		return false
	}
	s.killedAt = append(kept, now)
	s.log.Warn("the converter was killed; starting it again", "run", r.seq, "segment", r.next(), "restart", len(s.killedAt), "err", err)
	if len(kept) > 0 && !s.restLocked(r, killedRest) {
		return true
	}
	if err := s.startRunForLocked(r.next(), false, "killed converter"); err != nil {
		s.failErr = err
		return false
	}
	return true
}

func recentKills(at []time.Time, now time.Time) []time.Time {
	return slices.DeleteFunc(at, func(at time.Time) bool { return now.Sub(at) >= killedWindow })
}

// restLocked waits without the lock. It returns false when the film has ended or moved on.
func (s *Session) restLocked(r *run, d time.Duration) bool {
	var cancel <-chan struct{}
	if s.encoder != nil {
		cancel = s.encoder.cancel
	}
	s.mu.Unlock()
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-cancel:
	}
	s.mu.Lock()
	return !s.closed && !r.stopped && s.cur == r
}
