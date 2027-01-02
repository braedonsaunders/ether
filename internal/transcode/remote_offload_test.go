package transcode

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
)

func TestRuntimeHardwareFailureKeepsNodeInPool(t *testing.T) {
	fr := newFakeRunner()
	fr.failStart = func(args []string) (string, bool) {
		if argValue(args, "-c:v") == "h264_videotoolbox" {
			return "[h264_videotoolbox @ 0x1] Error: cannot create compression session", true
		}
		return "", false
	}
	m := newTestManager(t, fr, config.Transcode{HWAccel: "auto"})
	if !m.WorkingHardwareEncoder() {
		t.Fatal("WorkingHardwareEncoder() = false before runtime failure, want true")
	}
	s := startSession(t, m, transcodeRequest(t, "hw-fail-local"))
	if rec := get(t, s, 0); rec.Code != http.StatusOK {
		t.Fatalf("segment 0 after local CPU fallback: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := argValue(fr.lastStart(), "-c:v"); got != "libx264" {
		t.Fatalf("local session last encoder = %q, want libx264 fallback", got)
	}
	if !m.WorkingHardwareEncoder() {
		t.Fatal("one film took this node's card from the pool")
	}
}

func TestHardwareOnlyRemoteSessionFailsInsteadOfSoftwareFallback(t *testing.T) {
	fr := newFakeRunner()
	fr.failStart = func(args []string) (string, bool) {
		if argValue(args, "-c:v") == "h264_videotoolbox" {
			return "[h264_videotoolbox @ 0x1] Error: cannot create compression session", true
		}
		return "", false
	}
	m := newTestManager(t, fr, config.Transcode{HWAccel: "auto"}, WithHardwareOnly())
	if !m.WorkingHardwareEncoder() {
		t.Fatal("WorkingHardwareEncoder() = false before runtime failure, want true")
	}
	_, retirement, err := m.StartHLSOwned(context.Background(), transcodeRequest(t, "hw-only-remote"))
	if err != nil {
		t.Fatalf("StartHLSOwned: %v", err)
	}

	select {
	case <-retirement.EncoderDone():
	case <-time.After(10 * time.Second):
		t.Fatal("hardware-only remote session did not retire after runtime GPU failure")
	}

	if !m.WorkingHardwareEncoder() {
		t.Fatal("one film took this node's card from the pool")
	}

	fr.mu.Lock()
	starts := append([][]string(nil), fr.starts...)
	fr.mu.Unlock()
	if len(starts) == 0 {
		t.Fatal("expected at least one hardware ffmpeg start attempt")
	}
	sawHW := false
	for i, args := range starts {
		enc := argValue(args, "-c:v")
		if enc == "h264_videotoolbox" {
			sawHW = true
		}
		if enc == "libx264" || enc == "libx265" {
			t.Fatalf("hardware-only remote manager launched software encoder %q on attempt %d", enc, i+1)
		}
	}
	if !sawHW {
		t.Fatalf("expected hardware encoder attempt, got starts=%v", starts)
	}
}

func TestPlainFFmpegCrashKeepsHealthyHardwareInPool(t *testing.T) {
	var attempts atomic.Int32
	fr := newFakeRunner()
	fr.failStart = func(args []string) (string, bool) {
		if attempts.Add(1) == 1 {
			return "http://127.0.0.1:1/source/t: Connection reset by peer", true
		}
		return "", false
	}
	m := newTestManager(t, fr, config.Transcode{HWAccel: "auto"}, WithHardwareOnly())
	if !m.WorkingHardwareEncoder() {
		t.Fatal("WorkingHardwareEncoder() = false before plain crash, want true")
	}
	var onChangeCalls atomic.Int32
	m.OnChange(func() { onChangeCalls.Add(1) })

	s := startSession(t, m, transcodeRequest(t, "hw-plain-crash"))
	if rec := get(t, s, 0); rec.Code != http.StatusOK {
		t.Fatalf("segment 0 after plain ffmpeg crash retry: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if fr.startCount() < 2 {
		t.Fatalf("startCount() = %d, want >= 2 after retry", fr.startCount())
	}
	if got := argValue(fr.lastStart(), "-c:v"); got != "h264_videotoolbox" {
		t.Fatalf("last encoder after plain crash = %q, want h264_videotoolbox", got)
	}
	if !m.WorkingHardwareEncoder() {
		t.Fatal("WorkingHardwareEncoder() = false after non-encoder ffmpeg crash, want true")
	}
	if got := onChangeCalls.Load(); got != 0 {
		t.Fatalf("onChangeCalls = %d after non-encoder ffmpeg crash, want 0", got)
	}
}

func TestSingleBudgetLocalAndRemoteSlots(t *testing.T) {
	m := newTestManager(t, newFakeRunner(), config.Transcode{MaxTranscodes: 2})
	ctx := t.Context()

	slotEvents := make(chan struct{}, 16)
	m.OnSlotChange(func() {
		select {
		case slotEvents <- struct{}{}:
		default:
		}
	})

	_, localRelease, err := m.AcquireTranscodeSlot(ctx, SlotViewer)
	if err != nil {
		t.Fatalf("AcquireTranscodeSlot(SlotViewer): %v", err)
	}
	defer localRelease()

	var preempted atomic.Bool
	remoteRelease, err := m.AcquireRemoteSlot(ctx, "", func() {
		preempted.Store(true)
	})
	if err != nil {
		t.Fatalf("AcquireRemoteSlot(1): %v", err)
	}
	defer remoteRelease()

	if got := m.LocalEncodingCount(); got != 1 {
		t.Fatalf("LocalEncodingCount() = %d, want 1", got)
	}
	if got := m.RemoteEncodingCount(); got != 1 {
		t.Fatalf("RemoteEncodingCount() = %d, want 1", got)
	}
	if got := m.EncodingCount(); got != 2 {
		t.Fatalf("EncodingCount() = %d, want 2", got)
	}

	// A second remote slot exceeds MaxTranscodes=2 and fails immediately with ErrTooManyTranscodes.
	if r2, err := m.AcquireRemoteSlot(ctx, "", nil); !errors.Is(err, ErrTooManyTranscodes) {
		if r2 != nil {
			r2()
		}
		t.Fatalf("second AcquireRemoteSlot err = %v, want ErrTooManyTranscodes", err)
	}

	// Voluntary release must not invoke onPreempt and must free the remote slot.
	remoteRelease()
	if preempted.Load() {
		t.Fatal("voluntary remoteRelease unexpectedly invoked onPreempt")
	}
	if got := m.RemoteEncodingCount(); got != 0 {
		t.Fatalf("RemoteEncodingCount() after release = %d, want 0", got)
	}
	if got := m.LocalEncodingCount(); got != 1 {
		t.Fatalf("LocalEncodingCount() after release = %d, want 1", got)
	}
	if got := m.EncodingCount(); got != 1 {
		t.Fatalf("EncodingCount() after release = %d, want 1", got)
	}

	select {
	case <-slotEvents:
	case <-time.After(10 * time.Second):
		t.Fatal("OnSlotChange callback did not fire on slot transitions")
	}

	// Remote slot preempts a background slot when full.
	bgCtx, bgRelease, err := m.AcquireTranscodeSlot(ctx, SlotBackground)
	if err != nil {
		t.Fatalf("AcquireTranscodeSlot(SlotBackground): %v", err)
	}
	defer bgRelease()
	remoteRelease2, err := m.AcquireRemoteSlot(ctx, "", nil)
	if err != nil {
		t.Fatalf("AcquireRemoteSlot should preempt SlotBackground: %v", err)
	}
	defer remoteRelease2()
	if !errors.Is(bgCtx.Err(), context.Canceled) {
		t.Fatalf("background slot was not canceled by remote slot preemption: %v", bgCtx.Err())
	}
	if got := m.RemoteEncodingCount(); got != 1 {
		t.Fatalf("RemoteEncodingCount() after preempting background = %d, want 1", got)
	}
}

func TestLocalViewerPreemptsRemoteSlotWithoutStarvation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newTestManager(t, newFakeRunner(), config.Transcode{MaxTranscodes: 1})
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()

		preempted := make(chan struct{}, 1)
		remoteRelease, err := m.AcquireRemoteSlot(ctx, "", func() {
			select {
			case preempted <- struct{}{}:
			default:
			}
		})
		if err != nil {
			t.Fatalf("AcquireRemoteSlot: %v", err)
		}
		if got := m.RemoteEncodingCount(); got != 1 {
			t.Fatalf("RemoteEncodingCount() = %d, want 1", got)
		}

		// Local viewer arrives while MaxTranscodes=1 is occupied by a remote slot:
		// must preempt the remote slot immediately without blocking or failing.
		_, viewerRelease, err := m.AcquireTranscodeSlot(ctx, SlotViewer)
		if err != nil {
			t.Fatalf("AcquireTranscodeSlot(SlotViewer) failed instead of preempting remote: %v", err)
		}
		defer viewerRelease()

		select {
		case <-preempted:
		case <-ctx.Done():
			t.Fatal("timed out waiting for remote slot onPreempt callback")
		}

		if got := m.LocalEncodingCount(); got != 1 {
			t.Fatalf("LocalEncodingCount() = %d, want 1", got)
		}
		if got := m.RemoteEncodingCount(); got != 0 {
			t.Fatalf("RemoteEncodingCount() = %d, want 0", got)
		}
		if got := m.EncodingCount(); got != 1 {
			t.Fatalf("EncodingCount() = %d, want 1", got)
		}

		// Late release of the preempted remote slot must not alter the local viewer's budget.
		remoteRelease()
		remoteRelease()
		if got := m.EncodingCount(); got != 1 {
			t.Fatalf("EncodingCount() after late remoteRelease = %d, want 1", got)
		}
	})
}

// A conversion that can't go on anywhere else gives no callback to move it, and
// keeps its place.
func TestRemoteSlotThatCannotMoveIsKept(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newTestManager(t, newFakeRunner(), config.Transcode{MaxTranscodes: 1})
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		release, err := m.AcquireRemoteSlot(ctx, "", nil)
		if err != nil {
			t.Fatalf("AcquireRemoteSlot: %v", err)
		}
		defer release()
		if _, viewerRelease, err := m.AcquireTranscodeSlot(ctx, SlotViewer); err == nil {
			viewerRelease()
			t.Fatal("a local viewer took the place of a conversion that cannot move")
		}
		if got := m.RemoteEncodingCount(); got != 1 {
			t.Fatalf("RemoteEncodingCount() = %d, want 1", got)
		}
	})
}

// A play's own encoder, or the place another server holds here for it, is not
// counted when that play asks where to be converted.
func TestConvertingCountLeavesOutOnePlay(t *testing.T) {
	m := newTestManager(t, newFakeRunner(), config.Transcode{MaxTranscodes: 4})
	ctx := t.Context()
	request := transcodeRequest(t, "seeking")
	request.ActivitySourceID = "play-1"
	if _, err := m.StartHLS(ctx, request); err != nil {
		t.Fatal(err)
	}
	defer m.Stop("seeking")
	release, err := m.AcquireRemoteSlot(ctx, "elsewhere", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	for _, tc := range []struct {
		session, play string
		want          int
	}{
		{"", "", 2},
		{"another", "play-2", 2},
		{"seeking", "", 1},
		{"restarted", "play-1", 1},
		{"elsewhere", "", 1},
	} {
		if got := m.DistributedConverting(tc.session, tc.play); got != tc.want {
			t.Errorf("without session %q, play %q: %d conversions, want %d", tc.session, tc.play, got, tc.want)
		}
	}
}

func TestLocalViewerPreemptsBackgroundBeforeRemote(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newTestManager(t, newFakeRunner(), config.Transcode{MaxTranscodes: 2})
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()

		var remotePreempted atomic.Bool
		remoteRelease, err := m.AcquireRemoteSlot(ctx, "", func() {
			remotePreempted.Store(true)
		})
		if err != nil {
			t.Fatalf("AcquireRemoteSlot: %v", err)
		}
		defer remoteRelease()

		bgCtx, bgRelease, err := m.AcquireTranscodeSlot(ctx, SlotBackground)
		if err != nil {
			t.Fatalf("AcquireTranscodeSlot(SlotBackground): %v", err)
		}
		defer bgRelease()

		// First local viewer must preempt SlotBackground, preserving SlotRemote.
		_, v1Release, err := m.AcquireTranscodeSlot(ctx, SlotViewer)
		if err != nil {
			t.Fatalf("AcquireTranscodeSlot(SlotViewer 1): %v", err)
		}
		defer v1Release()
		if !errors.Is(bgCtx.Err(), context.Canceled) {
			t.Fatalf("background slot was not preempted first: %v", bgCtx.Err())
		}
		if remotePreempted.Load() || m.RemoteEncodingCount() != 1 {
			t.Fatalf("remote slot was preempted while background was available (preempted=%v remote=%d)", remotePreempted.Load(), m.RemoteEncodingCount())
		}

		// Second local viewer must now preempt SlotRemote.
		_, v2Release, err := m.AcquireTranscodeSlot(ctx, SlotViewer)
		if err != nil {
			t.Fatalf("AcquireTranscodeSlot(SlotViewer 2): %v", err)
		}
		defer v2Release()
		if m.RemoteEncodingCount() != 0 || m.LocalEncodingCount() != 2 {
			t.Fatalf("after second viewer: local=%d remote=%d, want local=2 remote=0", m.LocalEncodingCount(), m.RemoteEncodingCount())
		}
	})
}
