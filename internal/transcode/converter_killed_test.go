package transcode

import (
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/encguard"
)

// diedOf is what is told of a converter that ended by a signal, straight or by its guardian.
// Windows only knows the one for a division by zero, and only the guardian translates it.
func diedOf(t *testing.T, signal string, guarded bool) error {
	t.Helper()
	args := []string{"/bin/sh", "-c", "kill -" + signal + " $$"}
	if runtime.GOOS == "windows" {
		if signal != "FPE" || !guarded {
			t.Skip("signals")
		}
		args = []string{os.Getenv("ComSpec"), "/c", "exit", "-1073741676"}
	}
	cmd := exec.Command(args[0], args[1:]...)
	if guarded {
		self, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		cmd = exec.Command(self, append([]string{encguard.Arg}, args...)...)
		cmd.Env = append(os.Environ(), encguard.Env+"=1")
		if _, err := cmd.StdinPipe(); err != nil { // the guardian ends it when this closes
			t.Fatal(err)
		}
	}
	err := cmd.Run()
	if err == nil {
		t.Fatal("it ended well")
	}
	return err
}

func TestOnlyAKillSaysNothingAboutTheFilm(t *testing.T) {
	for signal, want := range map[string]bool{"KILL": true, "TERM": true, "SEGV": false, "ABRT": false} {
		for _, guarded := range []bool{false, true} {
			if err := diedOf(t, signal, guarded); killedFromOutside(err) != want {
				t.Errorf("%s, guarded %v: %v", signal, guarded, err)
			}
		}
	}
}

// ffmpeg's DASH writer divides by zero on Intel and AMD processors when a run finds no
// picture. That is the end of the picture and nothing worse, when nothing else was said.
func TestACrashWithoutAPictureIsAnEmptyRun(t *testing.T) {
	const said = "[fc#0 @ 0x1] [vo0->#0:0 @ 0x2] No filtered frames for output stream, trying to initialize anyway.\n" +
		"[dash @ 0x3] No bit rate set for stream 0\n[mp4 @ 0x4] track 0: codec frame size is not set"
	crash := diedOf(t, "FPE", true)
	if r := (&run{startSeg: 11, err: crash}); !r.ranEmpty(said) || r.ranEmpty("[http @ 0x5] Stream ends prematurely at 512, should be 34183\n"+said) ||
		killedFromOutside(crash) {
		t.Errorf("%v is taken for something else", crash)
	}
	if r := (&run{startSeg: 11, produced: 1, err: crash}); r.ranEmpty(said) {
		t.Error("a run with a picture is called empty")
	}
	if runtime.GOOS == "windows" {
		return
	}
	if r := (&run{startSeg: 11, err: diedOf(t, "SEGV", true)}); r.ranEmpty(said) {
		t.Error("every crash is called an empty run")
	}
}

// exitedWith is what is told of a converter that ended with an exit code, as on Windows
// one does that somebody killed.
func exitedWith(t *testing.T, code string) error {
	t.Helper()
	args := []string{"/bin/sh", "-c", "exit " + code}
	if runtime.GOOS == "windows" {
		args = []string{os.Getenv("ComSpec"), "/c", "exit", code}
	}
	err := exec.Command(args[0], args[1:]...).Run()
	if err == nil {
		t.Fatal("it ended well")
	}
	return err
}

func TestOnlyAConverterThatSaysNothingIsStartedAgain(t *testing.T) {
	const amdgpu = "amdgpu: os_same_file_description couldn't determine if two DRM fds reference the same file description.\nIf they do, bad things may happen!"
	ended := exitedWith(t, "1")
	for _, c := range []struct {
		produced int
		said     string
		levels   bool
		err      error
		want     bool
	}{
		{12, "", true, ended, true},
		{12, "", false, ended, true},
		{0, "", true, ended, false}, // it never made a piece: that can be the film or the card
		{12, "[h264_qsv @ 0x1] [error] Error during encoding: device failed (-17)", true, ended, false},
		{12, "[h264_qsv @ 0x1] Error during encoding: device failed (-17)", false, ended, false},
		{12, amdgpu, true, ended, true},
		{0, amdgpu, true, ended, false},
		{12, amdgpu, false, ended, false}, // nobody can tell whose words these are
		{12, "[mpegts @ 0x1] [warning] Timestamps are unset in a packet for stream 0", true, ended, true},
		{12, amdgpu + "\n[out#0/hls @ 0x1] [error] Error writing trailer", true, ended, false},
		{12, "radv: VK_ERROR_DEVICE_LOST", true, ended, false}, // the card is gone: not on it again
		{12, "", true, errors.New("it could not be started"), false},
		{12, "", true, nil, false},
	} {
		r := &run{produced: c.produced, stderr: newTailBuffer(4), levels: c.levels}
		for _, line := range strings.Split(c.said, "\n") {
			r.heard(line)
		}
		if got := r.endedWithoutAWord(c.err); got != c.want {
			t.Errorf("%d pieces, %q, marked %v, %v: %v", c.produced, c.said, c.levels, c.err, got)
		}
	}
}

// What a converter wrote is kept as it always was, without the levels: logs, reports and
// everything that looks for a fault in it read it that way.
func TestLevelsStayOutOfWhatIsKept(t *testing.T) {
	for wrote, kept := range map[string]string{
		"[error] Error opening input file":                                         "Error opening input file",
		"[h264 @ 0x55d0c8] [error] Reference 2 >= 2":                               "[h264 @ 0x55d0c8] Reference 2 >= 2",
		"[vist#0:0/h264 @ 000001D2F0] [dec:h264 @ 0x5] [warning] corrupt picture":  "[vist#0:0/h264 @ 000001D2F0] [dec:h264 @ 0x5] corrupt picture",
		"    Last message repeated 3 times":                                        "    Last message repeated 3 times",
		"x265 [error]: no memory":                                                  "x265 [error]: no memory",
		"Svt[info]: ready":                                                         "Svt[info]: ready",
		"[in#0 @ 0x1] Opening 'A Film [error] of 1999.mkv'":                        "[in#0 @ 0x1] Opening 'A Film [error] of 1999.mkv'",
		"[in#0 @ 0x1] [warning] 'A Film [error] of 1999.mkv' has no index at all.": "[in#0 @ 0x1] 'A Film [error] of 1999.mkv' has no index at all.",
	} {
		if got := withoutLevel(wrote); got != kept {
			t.Errorf("%q is kept as %q", wrote, got)
		}
	}
}

// Without the marks nobody can tell whose words they are.
func TestOnlyMarkedLinesCountAsMarked(t *testing.T) {
	for level, want := range map[string]bool{"warning": true, "error": false, "level+error": false} {
		args := []string{"-nostdin", "-loglevel", level, "-i", "film.mkv"}
		if got, marked := withLevels(args); marked != want || args[2] != level || !marked && got[2] != level {
			t.Errorf("%s: %v, marked %v", level, got, marked)
		}
	}
}

// A driver prints a line at every start and a warning is no reason. A converter that falls
// over then goes on at once on the same card. One that gives its reason goes its own way.
func TestWhatADriverPrintsIsNoReason(t *testing.T) {
	for name, tc := range map[string]struct {
		said string
		same bool
	}{
		"a driver":        {"amdgpu: os_same_file_description couldn't determine\nIf they do, bad things may happen!\n", true},
		"a warning":       {"[mpegts @ 0x55d0] [warning] Timestamps are unset\n", true},
		"ffmpeg's reason": {"[h264_vaapi @ 0x55d0] [error] Encode failed: device failed\n", false},
	} {
		t.Run(name, func(t *testing.T) {
			fr := newFakeRunner()
			fr.segGate = make(chan struct{}, 10)
			m := newTestManager(t, fr, config.Transcode{HWAccel: "auto"}, WithBuffering(time.Hour, 0, 0))
			s := startSession(t, m, transcodeRequest(t, "driver"))
			fr.segGate <- struct{}{}
			if code := get(t, s, 0).Code; code != http.StatusOK {
				t.Fatalf("the first segment: %d", code)
			}
			s.mu.Lock()
			first := s.cur
			s.mu.Unlock()
			p, card := fr.lastProc(), argValue(fr.lastStart(), "-c:v")
			if card == "libx264" {
				t.Fatal("the film isn't on the card")
			}
			_, _ = io.WriteString(p.stderr, tc.said)
			p.fate = exitedWith(t, "1")
			p.Stop()
			waitFor(t, "a new converter", func() bool { return fr.startCount() > 1 })
			s.mu.Lock()
			killed := len(s.killedAt)
			s.mu.Unlock()
			if now := argValue(fr.lastStart(), "-c:v"); (now == card) != tc.same || (killed == 1) != tc.same {
				t.Errorf("it had %s, then %s, and counts %d kills", card, now, killed)
			}
			if kept := first.stderr.String(); kept == "" || ffmpegError.MatchString(kept) || strings.Contains(kept, "[warning]") {
				t.Errorf("kept is %q", kept)
			}
		})
	}
}

// Somebody kills the converter of a healthy film, as a machine short of memory does. It
// goes on twice on the same copy and the same card. The third time in a row the film goes
// the way of a failed source, and on Windows, where nobody knows that it was a kill, the
// way of a failed card.
func TestAKilledConverterStartsAgainOnTheSameCopy(t *testing.T) {
	for name, tc := range map[string]struct {
		killed        error
		dash, windows bool
	}{
		"HLS":            {killed: diedOf(t, "KILL", false)},
		"DASH":           {killed: diedOf(t, "KILL", false), dash: true},
		"HLS on Windows": {killed: exitedWith(t, "1"), windows: true},
	} {
		t.Run(name, func(t *testing.T) {
			killed, dash := tc.killed, tc.dash
			fr := newFakeRunner()
			fr.segGate = make(chan struct{}, 1000)
			var gaveUp atomic.Int32
			m := newTestManager(t, fr, config.Transcode{HWAccel: "auto"}, WithBuffering(time.Hour, 0, 0),
				WithFailureHandler(func(string, time.Duration, error) { gaveUp.Add(1) }))
			req := transcodeRequest(t, "killed")
			if dash {
				req.Protocol, req.Decision.Container = core.ProtocolDASH, ContainerFMP4
			}
			s := startSession(t, m, req)
			ask := func(n int) int {
				if dash {
					return media(t, s, 0, n).Code
				}
				return get(t, s, n).Code
			}
			kill := func() {
				fr.mu.Lock()
				p := fr.procs[len(fr.procs)-1]
				fr.mu.Unlock()
				p.fate = killed
				p.Stop()
			}
			card := argValue(fr.lastStart(), "-c:v")
			for n := range 3 {
				fr.segGate <- struct{}{}
				if dash { // three chunks make a segment and show that it is whole
					fr.segGate <- struct{}{}
					fr.segGate <- struct{}{}
				}
				if code := ask(n); code != http.StatusOK {
					t.Fatalf("segment %d after %d kills: %d", n, n, code)
				}
				if n < 2 {
					kill()
				}
			}
			if starts, given := fr.startCount(), gaveUp.Load(); starts != 3 || given != 0 {
				t.Errorf("%d starts, and the copy was given up %d times", starts, given)
			}
			if now := argValue(fr.lastStart(), "-c:v"); now != card {
				t.Errorf("the card was changed: %s, then %s", card, now)
			}

			kill()
			if tc.windows {
				waitFor(t, "the third kill in a row counts", func() bool { return fr.startCount() == 4 })
				if now := argValue(fr.lastStart(), "-c:v"); now != "libx264" || gaveUp.Load() != 0 {
					t.Errorf("the film goes on with %s, and the copy was given up %d times", now, gaveUp.Load())
				}
			} else {
				waitFor(t, "the third kill in a row counts", func() bool { return gaveUp.Load() > 0 })
			}
		})
	}
}

// A channel's converter has its own way back. A kill leaves its card alone, too.
func TestAKilledChannelLeavesTheCardAlone(t *testing.T) {
	for name, tc := range map[string]struct {
		fate  error
		stays bool
	}{
		"killed": {fate: diedOf(t, "KILL", false), stays: true},
		// Only the channel itself leaves the card: nobody knows what ended it.
		"killed on Windows": {fate: errors.New("exit status 1")},
	} {
		t.Run(name, func(t *testing.T) {
			fr := newFakeRunner()
			m := newTestManager(t, fr, config.Transcode{HWAccel: "auto"}, WithBuffering(time.Hour, 0, 0))
			req := transcodeRequest(t, "channel")
			req.LiveInput, req.Info.Duration = true, 0
			s := startSession(t, m, req)
			if code := get(t, s, 0).Code; code != http.StatusOK {
				t.Fatalf("the first segment: %d", code)
			}
			card := argValue(fr.lastStart(), "-c:v")
			if card == "libx264" {
				t.Fatal("the channel isn't on the card")
			}
			fr.mu.Lock()
			p := fr.procs[len(fr.procs)-1]
			fr.mu.Unlock()
			p.fate = tc.fate
			p.Stop()
			waitFor(t, "a new converter for the channel", func() bool { return fr.startCount() > 1 })
			if now := argValue(fr.lastStart(), "-c:v"); (now == card) != tc.stays {
				t.Errorf("the channel had %s, then %s", card, now)
			}
		})
	}
}

// The pieces of a measured archive and of a relayed copy can't be begun again at a
// segment. A killed converter of theirs goes the old way: the film never repeats a scene.
func TestAKilledConverterDoesNotRepeatAScene(t *testing.T) {
	killed := diedOf(t, "KILL", false)
	for name, tc := range map[string]struct {
		mark   func(*Session)
		starts int
	}{
		"a film":             {func(*Session) {}, 2},
		"a measured archive": {func(s *Session) { s.measuredArchive = true }, 1},
		"a relayed copy":     {func(s *Session) { s.cur.spec.RelayCopyStream = true }, 1},
	} {
		t.Run(name, func(t *testing.T) {
			fr := newFakeRunner()
			fr.segGate = make(chan struct{}, 10)
			m := newTestManager(t, fr, config.Transcode{HWAccel: "none"}, WithBuffering(time.Hour, 0, 0))
			s := startSession(t, m, transcodeRequest(t, "once"))
			fr.segGate <- struct{}{}
			if code := get(t, s, 0).Code; code != http.StatusOK {
				t.Fatalf("the first segment: %d", code)
			}
			s.mu.Lock()
			tc.mark(s)
			again := s.restartKilledLocked(s.cur, killed)
			s.measuredArchive = false
			s.mu.Unlock()
			if starts := fr.startCount(); starts != tc.starts || again != (tc.starts > 1) {
				t.Errorf("%d starts, want %d", starts, tc.starts)
			}
		})
	}
}

// The same with the real converter: the process itself is killed, not its guardian.
func TestIntegrationAFilmOutlivesItsConverter(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("signals")
	}
	e := newRealEnv(t, WithoutHWDetection(), WithBuffering(2*time.Second, 0, 0))
	e.gen(t, "film.mkv", 60, "-c:v", "libx264", "-preset", "ultrafast", "-g", "24", "-c:a", "aac", "-ac", "2")
	input := filepath.Join(e.dir, "film.mkv")
	info, err := e.m.Probe(t.Context(), input)
	if err != nil {
		t.Fatal(err)
	}
	s := startSession(t, e.m, core.HLSRequest{SessionID: "killed", InputURL: input, Info: *info, Decision: core.Decision{
		Kind: core.DecisionTranscode, Container: ContainerMPEGTS, VideoCodec: "h264", MaxHeight: 240, AudioCopy: true, AudioStream: 1, SubtitleStream: -1}})
	defer s.Close()
	kills := 0
	for n := range s.total {
		if code := get(t, s, n).Code; code != http.StatusOK {
			t.Fatalf("segment %d after %d kills: %d", n, kills, code)
		}
		s.mu.Lock()
		proc, _ := s.cur.proc.(interface{ PID() int })
		done := s.cur.finished
		s.mu.Unlock()
		if kills == 2 || done || proc == nil || proc.PID() <= 0 {
			continue
		}
		if p, err := os.FindProcess(proc.PID()); err == nil && p.Kill() == nil {
			kills++
			waitFor(t, "a new converter", func() bool {
				s.mu.Lock()
				defer s.mu.Unlock()
				return len(s.killedAt) == kills || s.cur.finished
			})
		}
	}
	if kills == 0 {
		t.Skip("the converter was done before it could be killed")
	}
	t.Logf("killed %d times", kills)
}
