package transcode

import (
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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

// Somebody kills the converter of a healthy film, as a machine short of memory does. It
// goes on twice on the same copy and the same card. The third time in a row the film goes
// the way of a failed source.
func TestAKilledConverterStartsAgainOnTheSameCopy(t *testing.T) {
	killed := diedOf(t, "KILL", false)
	for name, dash := range map[string]bool{"HLS": false, "DASH": true} {
		t.Run(name, func(t *testing.T) {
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
			if now, aside := argValue(fr.lastStart(), "-c:v"), cardsAside(m); now != card || aside != 0 {
				t.Errorf("the card was changed: %s, then %s, %d set aside", card, now, aside)
			}

			kill()
			waitFor(t, "the third kill in a row counts", func() bool { return gaveUp.Load() > 0 })
			if aside := cardsAside(m); aside != 0 {
				t.Errorf("three kills set %d cards aside", aside)
			}
		})
	}
}

// cardsAside counts the cards that nobody's film may use for now, by either of the two
// places that keep them.
func cardsAside(m *Manager) int {
	m.mu.Lock()
	aside := len(m.hwFailed)
	gate, card := m.hardwareGateLocked(), m.currentHardware().hw
	m.mu.Unlock()
	if gate.coolingDown(card) {
		aside++
	}
	return aside
}

// A channel's converter has its own way back. A kill leaves its card alone, too.
func TestAKilledChannelLeavesTheCardAlone(t *testing.T) {
	killed := diedOf(t, "KILL", false)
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
	p.fate = killed
	p.Stop()
	waitFor(t, "a new converter for the channel", func() bool { return fr.startCount() > 1 })
	if now, aside := argValue(fr.lastStart(), "-c:v"), cardsAside(m); now != card || aside != 0 {
		t.Errorf("the card was changed: %s, then %s, %d set aside", card, now, aside)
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
