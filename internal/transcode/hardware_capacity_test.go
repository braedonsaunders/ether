package transcode

import (
	"errors"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"
)

// What runs on a card keeps nobody off it: only the driver says when it is full. The
// charge of a run, which puts a second card first, stays until its process has gone.
func TestWhatRunsOnTheCardKeepsNobodyOffIt(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	runner := hardwareRunner{gate: &hardwareCapacity{}, log: log}
	heavy := Command{Args: []string{"-c:v", "hevc_vaapi", "-vaapi_device", "/dev/dri/renderD128"},
		hardwareLoad: hardwareLoad{width: 3840, height: 2160, tenBit: true}}
	light := Command{Args: []string{"-c:v", "h264_qsv", "-qsv_device", "/dev/dri/renderD128"},
		hardwareLoad: hardwareLoad{width: 1920, height: 1080}}
	device, _, _ := hardwareCommand(light)
	admitted := func(when string) {
		t.Helper()
		for range 3 {
			res, err := runner.gate.acquire(t.Context(), light, log)
			if err != nil {
				t.Fatalf("refused %s: %v", when, err)
			}
			defer res.release()
		}
	}
	child := &fakeProc{done: make(chan struct{}), kill: make(chan struct{})}
	active, err := runner.startUsing(t.Context(), heavy, func(Command) (Process, error) { return child, nil })
	if err != nil {
		t.Fatal(err)
	}
	go active.Stop()
	<-child.kill
	if used := runner.gate.otherLoad(device, light); used != integratedEncodeBudget {
		t.Fatalf("a run that is being ended counts %d", used)
	}
	admitted("beside a run that takes the whole card")
	close(child.done)
	<-active.Done()
	if used := runner.gate.otherLoad(device, light); used != 0 {
		t.Fatalf("a run that has ended counts %d", used)
	}

	failed := &fakeProc{done: make(chan struct{}), err: errors.New("driver failed")}
	p, err := runner.startUsing(t.Context(), heavy, func(Command) (Process, error) { return failed, nil })
	if err != nil {
		t.Fatal(err)
	}
	close(failed.done)
	<-p.Done()
	admitted("after a run that failed")
}

// Ether's own checks of a card wait while somebody uses it. Nobody waits for them.
func TestOwnChecksStepAsideForAFilm(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		log := slog.New(slog.DiscardHandler)
		film := Command{Args: []string{"-c:v", "hevc_vaapi", "-vaapi_device", "/dev/dri/renderD128"},
			hardwareLoad: hardwareLoad{width: 3840, height: 2160, tenBit: true}}
		for name, check := range map[string]Command{
			"a check":       {Args: film.Args, hardwareProbe: true},
			"a measurement": {Args: film.Args, measuring: true},
		} {
			gate := &hardwareCapacity{}
			playing, err := gate.acquire(t.Context(), film, log)
			if err != nil {
				t.Fatal(err)
			}
			at := check
			at.hardwareTry = true
			if _, err := gate.acquire(t.Context(), at, log); !errors.Is(err, errHardwareCapacity) {
				t.Errorf("%s that waits for nothing runs beside a film: %v", name, err)
			}
			began := time.Now()
			time.AfterFunc(time.Second, playing.release)
			checking, err := gate.acquire(t.Context(), check, log)
			if err != nil || time.Since(began) != time.Second {
				t.Fatalf("%s began after %v (%v), the film ended after 1s", name, time.Since(began), err)
			}
			began = time.Now()
			next, err := gate.acquire(t.Context(), film, log)
			if err != nil || time.Since(began) != 0 {
				t.Fatalf("beside %s a film starts after %v (%v)", name, time.Since(began), err)
			}
			next.release()
			checking.release()
		}
	})
}

func TestHardwareEncodeWeight(t *testing.T) {
	hd := hardwareLoad{width: 1920, height: 1080}
	uhd := hardwareLoad{width: 3840, height: 2160, tenBit: true}
	if got := hd.weight(integratedEncodeBudget); got != 2 {
		t.Errorf("1080p 8-bit costs %d units, want 2", got)
	}
	if got := uhd.weight(integratedEncodeBudget); got != integratedEncodeBudget {
		t.Errorf("4K Main10 costs %d units, want all %d", got, integratedEncodeBudget)
	}
	_, _, weight := hardwareCommand(Command{Args: []string{"-hwaccel", "vaapi", "-c:v", "copy"}})
	if weight != 0 {
		t.Errorf("copy with hardware decode charged %d units", weight)
	}
}

func TestAMDVAAPIUHDDecodeReservationFollowsInputAndProcess(t *testing.T) {
	runner := hardwareRunner{gate: &hardwareCapacity{}, log: slog.New(slog.DiscardHandler)}
	args := []string{"-hwaccel", "vaapi", "-c:v", "hevc_vaapi"}
	cmd := Command{Args: args, hardwareDevice: "/dev/dri/renderD128",
		hardwareLoad: hardwareLoad{width: 852, height: 480, tenBit: true, amdUHDDecode: true}}
	ctx := t.Context()
	child := &fakeProc{done: make(chan struct{}), kill: make(chan struct{})}
	active, err := runner.startUsing(ctx, cmd, func(Command) (Process, error) { return child, nil })
	if err != nil {
		t.Fatal(err)
	}
	go active.Stop()
	<-child.kill
	if _, err := runner.gate.acquire(ctx, cmd, runner.log); !errors.Is(err, errVAAPIUHDDecodeBusy) {
		t.Errorf("second UHD decoder while the first is stopping: %v", err)
	}
	raw := cmd
	raw.Args = args[:2]
	if _, err := runner.gate.acquire(ctx, raw, runner.log); !errors.Is(err, errVAAPIUHDDecodeBusy) {
		t.Errorf("decode-only UHD worker bypassed the occupied slot: %v", err)
	}

	for _, other := range []Command{
		{Args: args, hardwareDevice: "/dev/dri/renderD129", hardwareLoad: cmd.hardwareLoad},
		{Args: args[2:], hardwareDevice: cmd.hardwareDevice, hardwareLoad: cmd.hardwareLoad},
	} {
		res, err := runner.gate.acquire(ctx, other, runner.log)
		if err != nil {
			t.Error(err)
		}
		res.release()
	}
	close(child.done)
	<-active.Done()
	res, err := runner.gate.acquire(ctx, raw, runner.log)
	if err != nil {
		t.Fatal(err)
	}
	res.release()
}

func TestHardwareCapacitySharesRetiringPlaybackSlot(t *testing.T) {
	gate := &hardwareCapacity{}
	owner := hardwareOwner{&Manager{}, "viewer"}
	opening := Command{
		Args:          []string{"-hwaccel", "vaapi", "-c:v", "h264_vaapi"},
		hardwareLoad:  hardwareLoad{width: 426, height: 240, amdUHDDecode: true},
		hardwareOwner: owner,
		hardwareTry:   true,
	}
	log := slog.New(slog.DiscardHandler)
	ctx := t.Context()
	res, err := gate.acquire(ctx, opening, log)
	if err != nil {
		t.Fatal(err)
	}
	opening.hardwareReservation = res
	if err := res.borrow(opening); err != nil {
		t.Fatal(err)
	}
	res.release() // Retirement requested; the process still owns its claim.
	defer res.returnBorrowed()

	replacement := opening
	replacement.hardwareReservation = nil
	replacement.hardwareLoad.width, replacement.hardwareLoad.height, replacement.hardwareLoad.tenBit = 3840, 2160, true // the full budget
	if gate.denial(replacement, log) != nil {
		t.Fatal("outgoing rung blocked the replacement's route")
	}
	next, err := gate.acquire(ctx, replacement, log)
	if err != nil {
		t.Fatal(err)
	}
	device, _, _ := hardwareCommand(replacement)
	usage := next.state.usage(next.key)
	if usage.ownSlots != 1 || usage.ownWeight != integratedEncodeBudget || usage.otherSlots != 0 {
		t.Fatalf("overlapping claims must occupy one slot: %+v", usage)
	}
	other := replacement
	other.hardwareOwner.manager = &Manager{} // Another viewer can reuse the same session ID.
	if _, err := gate.acquire(ctx, other, log); !errors.Is(err, errVAAPIUHDDecodeBusy) {
		t.Fatalf("another viewer must still contend for UHD decode: %v", err)
	}
	next.release()
	if used := gate.otherLoad(device, other); used != 1 {
		t.Fatalf("retiring opening should retain its own weight after replacement release: %d", used)
	}
}
