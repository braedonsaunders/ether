package transcode

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/encguard"
	"github.com/braedonsaunders/ether/internal/hoststat"
)

// Command describes one ffmpeg/ffprobe invocation.
type Command struct {
	Path   string
	Args   []string
	Dir    string
	Stdout io.Writer
	Stderr io.Writer
	// Background runs the process below live outputs' scheduling priority
	// (copy-only playback and background jobs): a real-time Live TV encoder
	// must not miss its segment deadline because the host is busy.
	Background          bool
	PreviewPriority     bool
	channelWork         bool // charged by the channel ledger, not as on-demand work
	measuring           bool // measures this server; nobody's film waits for it
	hardwareLoad        hardwareLoad
	hardwareDevice      string
	hardwareTry         bool      // refused at once when there is no room
	hardwareAfterBrief  time.Time // with hardwareTry: may wait until then when only brief jobs take the room
	hardwareBrief       bool
	hardwareOwner       hardwareOwner
	hardwareReservation *hardwareReservation
	hardwareDecodeOnly  bool
	// The RTX video encoder is a separate process from its audio muxer.
	audioForHardwareVideo bool
	// Capability probes deliberately try unsupported profiles and options.
	hardwareProbe              bool
	hardwareBackend            string
	hardwareRejectedParameters func() bool
	hardwareWait               *time.Duration
}

// Process is a started long-running command (an ffmpeg HLS run).
type Process interface {
	// Done is closed when the process has exited.
	Done() <-chan struct{}
	// Err is the exit error; valid once Done is closed.
	Err() error
	// Stop kills the process and blocks until it is gone. It is safe to
	// call more than once and after exit.
	Stop()
	// Pause suspends the process (throttling); ErrPauseUnsupported where
	// the platform cannot.
	Pause() error
	// Resume continues a paused process.
	Resume() error
}

// Runner starts processes. The default runs real executables; tests inject
// fakes.
type Runner interface {
	// Start launches a long-running command.
	Start(cmd Command) (Process, error)
	// Run executes a command to completion, killing it when ctx ends.
	Run(ctx context.Context, cmd Command) error
}

// ErrPauseUnsupported is returned by Process.Pause on platforms that cannot
// suspend a process.
var ErrPauseUnsupported = errors.New("transcode: pausing processes is not supported on this platform")

// waitDelay bounds how long Run waits for output pipes after a kill.
const waitDelay = 4 * time.Second

// ExecRunner runs real executables with os/exec.
type ExecRunner struct{}

// A media process has a hard lifetime ceiling even if a caller loses its session.
const maxProcessLifetime = 24 * time.Hour

// stopPatience is how long Run waits for the end of a program it has stopped. A kill
// takes a moment. A graphics driver that doesn't let go of its process, or a guardian that
// stands still, would hold the caller for ever.
const stopPatience = 10 * time.Second

// Start implements Runner.
func (ExecRunner) Start(c Command) (Process, error) {
	p, err := startExec(context.Background(), c)
	if err != nil {
		return nil, err
	}
	return p, nil
}

// startExec starts c. ctx ends only the wait for its beginning.
func startExec(starting context.Context, c Command) (*execProcess, error) {
	path, err := exec.LookPath(c.Path)
	if err != nil {
		return nil, err
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	executable, err := os.Executable()
	if err != nil {
		return nil, err
	}
	control, lifetime, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(executable, append([]string{guardianArg, path}, c.Args...)...)
	cmd.Env = append(os.Environ(), guardianEnv+"=1")
	if c.PreviewPriority {
		cmd.Env = append(cmd.Env, guardianPriorityEnv+"=preview")
	} else if c.Background {
		cmd.Env = append(cmd.Env, guardianPriorityEnv+"=background")
	}
	cmd.Stdin = control
	cmd.WaitDelay = waitDelay
	cmd.Dir = c.Dir
	out := c.Stdout
	if out == nil {
		out = io.Discard
	}
	written := &outputLock{}
	output := &encoderOutput{dst: &synchronizedWriter{lock: written, dst: out}, pid: make(chan int, 1)}
	cmd.Stdout = output
	if c.Stderr != nil {
		cmd.Stderr = &synchronizedWriter{lock: written, dst: c.Stderr}
	}
	hideWindow(cmd)
	var releaseMemory func()
	if hoststat.SmallMemoryHost() && softwareVideoEncode(c) {
		var admitted bool
		releaseMemory, admitted = hoststat.ReserveSoftwareEncoderMemory(c.measuring)
		if !admitted {
			control.Close()
			lifetime.Close()
			return nil, errSoftwareEncoderBusy
		}
	}
	wait, err := encguard.Start(context.Background(), cmd)
	if err != nil {
		control.Close()
		lifetime.Close()
		if releaseMemory != nil {
			releaseMemory()
		}
		return nil, err
	}
	control.Close()
	p := &execProcess{name: c.Path, cmd: cmd, lifetime: lifetime, output: written, patience: stopPatience, done: make(chan struct{})}
	ctx, cancel := context.WithTimeout(context.Background(), maxProcessLifetime)
	go func() {
		defer cancel()
		select {
		case <-ctx.Done():
			p.Stop()
		case <-p.done:
		}
	}()
	go func() {
		state, err := wait()
		if releaseMemory != nil {
			releaseMemory()
		}
		lifetime.Close()
		p.finish(state, err)
	}()
	select {
	case p.pid = <-output.pid:
		return p, nil
	case <-p.done:
		select {
		case p.pid = <-output.pid:
			return p, nil
		default:
		}
		return nil, fmt.Errorf("transcode: encoder guardian failed: %w", p.err)
	case <-starting.Done():
		select {
		case p.pid = <-output.pid:
		default:
		}
		return nil, p.end(starting)
	}
}

// Run implements Runner.
func (ExecRunner) Run(ctx context.Context, c Command) error {
	ctx, cancel := context.WithTimeout(ctx, maxProcessLifetime)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	p, err := startExec(ctx, c)
	if err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return p.end(ctx)
	case <-p.Done():
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return p.Err()
	}

}

type execProcess struct {
	cmd                    *exec.Cmd
	lifetime               *os.File
	output                 *outputLock
	pid                    int // 0 until it has begun
	done                   chan struct{}
	state                  *os.ProcessState // nil if the guardian could not end yet
	err                    error
	stopOnce               sync.Once
	name                   string
	finishOnce, stopForced sync.Once
	patience               time.Duration // stopPatience
	mu                     sync.Mutex
	paused                 bool
}

func (p *execProcess) Done() <-chan struct{} { return p.done }

// PID identifies the encoder for optional process-tree resource sampling.
// It is deliberately not part of Process, so fake and alternate runners do
// not need to expose an operating-system process.
func (p *execProcess) PID() int { return p.pid }

// CPUTime reports completed process CPU usage, excluding wall-clock waits.
// While the process is running the values are zero; callers should sample
// only after Done closes. The channel synchronizes access to ProcessState.
func (p *execProcess) CPUTime() (user, system time.Duration) {
	select {
	case <-p.done:
		if state := p.state; state != nil {
			return state.UserTime(), state.SystemTime()
		}
	default:
	}
	return 0, 0
}

func (p *execProcess) Err() error {
	<-p.done
	return p.err
}

// Stop doesn't wait for ever either: the viewer waits for it with a seek or another
// quality, and the places of the conversion are given back when it is over.
func (p *execProcess) Stop() {
	p.askToEnd()
	if p.endsWithin(p.patience) {
		return
	}
	p.stopForced.Do(func() {
		p.kill()
		ended := p.endsWithin(p.patience)
		p.output.close()
		slog.Warn("transcode: a conversion did not end when it was stopped; its place is free again", "program", filepath.Base(p.name), "pid", p.pid,
			"guardian_ended", ended, "still_there", encoderLives(p.pid))
		if !ended {
			p.finish(nil, errLeftBehind)
		}
	})
	<-p.done
}

var errLeftBehind = errors.New("transcode: the program did not end when it was killed")

func (p *execProcess) finish(state *os.ProcessState, err error) {
	p.finishOnce.Do(func() {
		p.state, p.err = state, err
		close(p.done)
	})
}

func (p *execProcess) askToEnd() {
	p.stopOnce.Do(func() {
		select {
		case <-p.done:
		default:
			// Segments and playlists are written to temp files and renamed,
			// so a hard kill never leaves a half-written segment visible.
			_ = p.lifetime.Close()
		}
	})
}

// leftBehind is returned for a program that the system doesn't let go of. gone is closed
// if it ever does.
type leftBehind struct {
	error
	gone <-chan struct{}
}

func (e *leftBehind) Unwrap() error { return e.error }

// end is Stop for a program whose caller must go on, and returns why ctx ended. A program
// that the system doesn't let go of is left behind (leftBehind).
func (p *execProcess) end(ctx context.Context) error {
	p.askToEnd()
	if p.endsWithin(p.patience) || p.force() {
		return ctx.Err()
	}
	gone := make(chan struct{})
	go func() {
		defer close(gone)
		<-p.done
		for encoderLives(p.pid) {
			time.Sleep(10 * time.Second)
		}
	}()
	return &leftBehind{ctx.Err(), gone}
}

// force kills a program that did not end when it was asked to, and its guardian. It reports
// whether both are gone. A graphics driver can hold the program all the same; then nothing
// that it still writes arrives anywhere.
func (p *execProcess) force() (gone bool) {
	p.kill()
	gone = p.endsWithin(p.patience)
	for until := time.Now().Add(p.patience); gone && encoderLives(p.pid); time.Sleep(50 * time.Millisecond) {
		gone = time.Now().Before(until)
	}
	p.output.close()
	slog.Warn("transcode: a program did not end when it was stopped", "program", filepath.Base(p.name), "pid", p.pid, "ended_when_killed", gone)
	return gone
}

func (p *execProcess) kill() {
	if p.pid > 0 {
		killEncoderGroup(p.pid)
	}
	if p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
}

func (p *execProcess) endsWithin(d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-p.done:
		return true
	case <-timer.C:
		return false
	}
}

func (p *execProcess) Pause() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	select {
	case <-p.done:
		return nil
	default:
	}
	if p.paused {
		return nil
	}
	proc, err := os.FindProcess(p.pid)
	if err != nil {
		return err
	}
	defer proc.Release()
	if err := suspend(proc); err != nil {
		return err
	}
	p.paused = true
	return nil
}

func (p *execProcess) Resume() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	select {
	case <-p.done:
		p.paused = false
		return nil
	default:
	}
	if !p.paused {
		return nil
	}
	proc, err := os.FindProcess(p.pid)
	if err != nil {
		return err
	}
	defer proc.Release()
	if err := resume(proc); err != nil {
		return err
	}
	p.paused = false
	return nil
}

// Commands frequently combine stdout and stderr into a bytes.Buffer. Preserve
// os/exec's serialization even though stdout includes a private PID handshake.
type synchronizedWriter struct {
	lock *outputLock
	dst  io.Writer
}

func (w *synchronizedWriter) Write(p []byte) (int, error) {
	w.lock.mu.Lock()
	defer w.lock.mu.Unlock()
	if w.lock.closed {
		return len(p), nil
	}
	return w.dst.Write(p)
}

// outputLock is held while a program's output is passed on. Closed, nothing is any more.
// Closing waits for a write that is under way: whoever runs a program with a limit must
// give it a writer that doesn't wait for a reader.
type outputLock struct {
	mu     sync.Mutex
	closed bool
}

func (l *outputLock) close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
}
