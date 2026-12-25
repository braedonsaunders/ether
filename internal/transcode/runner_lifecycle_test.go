package transcode

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"testing/synctest"
	"time"
)

func TestEncoderLifecycleHelper(t *testing.T) {
	mode := os.Getenv("ETHER_TEST_ENCODER_MODE")
	switch mode {
	case "parent":
		os.Setenv("ETHER_TEST_ENCODER_MODE", "child")
		p, err := (ExecRunner{}).Start(Command{Path: os.Args[0], Args: []string{"-test.run=^TestEncoderLifecycleHelper$"}})
		if err != nil {
			os.Exit(10)
		}
		// Establish that the child is actually running before the parent exits.
		ready := false
		for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); {
			if b, err := os.ReadFile(os.Getenv("ETHER_TEST_ENCODER_HEARTBEAT")); err == nil && len(b) > 0 {
				ready = true
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if !ready {
			p.Stop()
			os.Exit(11)
		}
		// Deliberately bypass defer/shutdown, as an abrupt Ether exit does.
		os.WriteFile(os.Getenv("ETHER_TEST_ENCODER_PID"), []byte(strconv.Itoa(p.(*execProcess).PID())), 0600)
		os.Exit(0)
	case "child":
		// One appended line per beat, so a kill can never erase beats that
		// already landed (os.WriteFile truncates first: a kill between its
		// truncate and write left an empty file). Each beat holds the file
		// open before writing, so the guardian's kill often lands mid-write
		// and the death check exercises exactly that boundary.
		path := os.Getenv("ETHER_TEST_ENCODER_HEARTBEAT")
		// It ends by itself long after any test has given up on it.
		for i := range 15_000 {
			f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
			if err != nil {
				os.Exit(12)
			}
			time.Sleep(18 * time.Millisecond)
			fmt.Fprintf(f, "%d\n", i)
			f.Close()
			time.Sleep(2 * time.Millisecond)
		}
		os.Exit(0)
	case "output":
		os.Stdout.Write([]byte("encoder output"))
		os.Exit(0)
	case "wait":
		time.Sleep(5 * time.Minute)
		os.Exit(0)
	default:
		t.Skip("subprocess helper")
	}
}

func TestEncoderGuardianOutputAndCancellation(t *testing.T) {
	t.Setenv("ETHER_TEST_ENCODER_MODE", "output")
	var out bytes.Buffer
	if err := (ExecRunner{}).Run(context.Background(), Command{Path: os.Args[0], Args: []string{"-test.run=^TestEncoderLifecycleHelper$"}, Stdout: &out}); err != nil {
		t.Fatal(err)
	}
	if out.String() != "encoder output" {
		t.Fatalf("handshake leaked into output: %q", out.String())
	}
	t.Setenv("ETHER_TEST_ENCODER_MODE", "wait")
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := (ExecRunner{}).Run(ctx, Command{Path: os.Args[0], Args: []string{"-test.run=^TestEncoderLifecycleHelper$"}}); err != context.DeadlineExceeded {
		t.Fatalf("cancel: %v", err)
	}
}

// A guardian that stands still can't be asked to end its program. Whoever runs a program
// with a limit goes on all the same, and both are gone.
func TestStoppedProgramEndsWithoutItsGuardian(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a process can't be made to stand still here")
	}
	t.Setenv("ETHER_TEST_ENCODER_MODE", "wait")
	p, err := startExec(t.Context(), Command{Path: os.Args[0], Args: []string{"-test.run=^TestEncoderLifecycleHelper$"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := suspend(p.cmd.Process); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	p.patience = 100 * time.Millisecond
	for err := error(&leftBehind{}); err != context.Canceled; err = p.end(ctx, "helper") {
		if t.Context().Err() != nil {
			t.Fatal("still there")
		}
	}
	if encoderLives(p.pid) {
		t.Fatal("the program goes on without its guardian")
	}
}

// The driver can hold a program whose guardian is gone. It is there until it is really gone,
// also where nobody takes note of its end.
func TestProgramThatOutlivesItsGuardian(t *testing.T) {
	program := exec.Command(os.Args[0], "-test.run=^TestEncoderLifecycleHelper$")
	program.Env = append(os.Environ(), "ETHER_TEST_ENCODER_MODE=wait")
	if err := program.Start(); err != nil {
		t.Fatal(err)
	}
	reaped := false
	defer func() {
		if _ = program.Process.Kill(); !reaped {
			_ = program.Wait()
		}
	}()
	guardian := exec.Command(os.Args[0], "-test.run=^TestEncoderLifecycleHelper$")
	guardian.Env = program.Env
	if err := guardian.Start(); err != nil {
		t.Fatal(err)
	}
	p := &execProcess{cmd: guardian, output: &outputLock{}, pid: program.Process.Pid, patience: 500 * time.Millisecond, done: make(chan struct{})}
	go func() { _ = guardian.Wait(); close(p.done) }()
	if !encoderLives(p.pid) {
		t.Fatal("a program that runs counts as gone")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, left := errors.AsType[*leftBehind](p.end(ctx, "helper")); !left {
		t.Fatal("a program that outlives its guardian counts as ended")
	}
	<-p.done
	if runtime.GOOS == "windows" || runtime.GOOS == "linux" {
		_ = program.Process.Kill()
		for deadline := time.Now().Add(time.Minute); encoderLives(p.pid); time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("one that was killed counts as there")
			}
		}
	}
	_ = program.Process.Kill()
	_ = program.Wait()
	reaped = true
	if encoderLives(p.pid) || !p.force("helper") {
		t.Error("one that is gone counts as there")
	}
}

// hangingRunner runs checks that the driver never lets go of.
type hangingRunner struct {
	Runner
	runs int
	gone chan struct{}
}

func (r *hangingRunner) Run(ctx context.Context, _ Command) error {
	r.runs++
	<-ctx.Done()
	return (&execProcess{cmd: &exec.Cmd{}, output: &outputLock{}, patience: stopPatience, done: r.gone}).end(ctx, "ffmpeg")
}

// A check whose program never ends gives its place back and says nothing about the card.
// Nobody starts a second one while the first still lives.
func TestCheckThatNeverEndsIsLeftBehind(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hangs := &hangingRunner{gone: make(chan struct{})}
		r := hardwareRunner{Runner: hangs, gate: &hardwareCapacity{}, log: slog.New(slog.DiscardHandler)}
		d := hwDetector{runner: r, ffmpeg: "ffmpeg"}
		check := func() (time.Duration, error) {
			start := time.Now()
			err := d.testRun(t.Context(), testEncodeArgs(AccelVideoToolbox, "h264_videotoolbox"))
			return time.Since(start), err
		}
		if took, err := check(); !errors.Is(err, context.DeadlineExceeded) || took != 20*time.Second+2*stopPatience {
			t.Fatalf("after %v: %v", took, err)
		}
		time.Sleep(time.Hour)
		if took, err := check(); !endedWithoutAnswer(t.Context(), err) || took != 0 || hangs.runs != 1 {
			t.Fatalf("beside the one that hangs, after %v, %d runs: %v", took, hangs.runs, err)
		}
		// A film may use the card.
		film := Command{Args: []string{"-c:v", "h264_videotoolbox"}, hardwareTry: true}
		if res, err := r.gate.acquire(t.Context(), film, r.log); err != nil {
			t.Fatalf("a film: %v", err)
		} else {
			res.release()
		}
		close(hangs.gone)
		synctest.Wait()
		if _, err := check(); !errors.Is(err, context.DeadlineExceeded) || hangs.runs != 2 {
			t.Fatalf("after it has ended, %d runs: %v", hangs.runs, err)
		}
	})
}

// A session/cleanup lock must not be required to stop an owned process. Use the
// existing helper executable, keeping ordinary tests independent of FFmpeg.
func TestEncoderLifetimeFencesProcessOutsideCleanupQueue(t *testing.T) {
	t.Setenv("ETHER_TEST_ENCODER_MODE", "wait")
	life := &encoderLifetime{cancel: make(chan struct{})}
	for _, late := range []bool{false, true} {
		p, err := (ExecRunner{}).Start(Command{Path: os.Args[0], Args: []string{"-test.run=^TestEncoderLifecycleHelper$"}})
		if err != nil {
			t.Fatal(err)
		}
		life.mu.Lock() // cleanup and session-state progress deliberately unavailable
		life.fenceProcess(p, nil)
		if !late {
			close(life.cancel)
		}
		select {
		case <-p.Done():
		case <-time.After(time.Minute):
			life.mu.Unlock()
			p.Stop()
			t.Fatal("lease cancellation did not terminate owned process")
		}
		life.mu.Unlock()
	}
}

func TestEncoderDiesAfterParentExit(t *testing.T) {
	dir := t.TempDir()
	heartbeat, pidFile := filepath.Join(dir, "heartbeat"), filepath.Join(dir, "pid")
	cmd := exec.Command(os.Args[0], "-test.run=^TestEncoderLifecycleHelper$")
	cmd.Env = append(os.Environ(), "ETHER_TEST_ENCODER_MODE=parent", "ETHER_TEST_ENCODER_PID="+pidFile, "ETHER_TEST_ENCODER_HEARTBEAT="+heartbeat)
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	pidBytes, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(string(pidBytes))
	if err != nil {
		t.Fatal(err)
	}
	// Cleanup owns only the child created by this test if a regression keeps it alive.
	defer func() {
		if p, err := os.FindProcess(pid); err == nil {
			p.Kill()
			p.Release()
		}
	}()
	read := func() []byte {
		b, err := os.ReadFile(heartbeat)
		if err != nil {
			t.Fatalf("read heartbeat: %v", err)
		}
		return b
	}
	// The guardian needs a moment. The encoder is gone once no beat comes for a
	// second, fifty beats long.
	first, second := read(), []byte(nil)
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); first = second {
		time.Sleep(time.Second)
		if second = read(); bytes.Equal(first, second) {
			break
		}
	}
	// The parent only exits once it has seen a beat, and beats are append-only,
	// so an empty file means the protocol lost a completed beat.
	if len(first) == 0 {
		t.Fatal("heartbeat file is empty although the parent saw the encoder start")
	}
	if !bytes.Equal(first, second) {
		t.Fatalf("encoder survived parent exit: heartbeat grew from %d to %d beats",
			bytes.Count(first, []byte("\n")), bytes.Count(second, []byte("\n")))
	}
}

func TestPauseResumeNoOpAfterProcessDone(t *testing.T) {
	t.Setenv("ETHER_TEST_ENCODER_MODE", "output")
	p, err := (ExecRunner{}).Start(Command{Path: os.Args[0], Args: []string{"-test.run=^TestEncoderLifecycleHelper$"}})
	if err != nil {
		t.Fatal(err)
	}
	<-p.Done()
	if err := p.Pause(); err != nil {
		t.Fatalf("Pause after exit returned error: %v", err)
	}
	if err := p.Resume(); err != nil {
		t.Fatalf("Resume after exit returned error: %v", err)
	}

	// Simulate PID reuse after exit: a live unrelated process now owns p.pid
	// while p.done is already closed. Neither Pause nor Resume may signal it.
	dir := t.TempDir()
	heartbeat := filepath.Join(dir, "heartbeat")
	victim := exec.Command(os.Args[0], "-test.run=^TestEncoderLifecycleHelper$")
	victim.Env = append(os.Environ(), "ETHER_TEST_ENCODER_MODE=child", "ETHER_TEST_ENCODER_HEARTBEAT="+heartbeat)
	if err := victim.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = victim.Process.Kill()
		_ = victim.Wait()
	}()
	beats := func() int {
		b, _ := os.ReadFile(heartbeat)
		return len(b)
	}
	waitFor(t, "the other process", func() bool { return beats() > 0 })
	done := make(chan struct{})
	close(done)
	reused := &execProcess{pid: victim.Process.Pid, done: done}
	if err := reused.Pause(); err != nil {
		t.Fatalf("Pause on exited process with reused pid: %v", err)
	}
	before := beats()
	waitFor(t, "a beat of the process that has the number now: Pause froze it", func() bool { return beats() > before })
	reused.paused = true
	if err := reused.Resume(); err != nil {
		t.Fatalf("Resume on exited process with reused pid: %v", err)
	}
}
