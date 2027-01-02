package transcode

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

func TestPassingEncoderPressureMustNotSettleHardwareCache(t *testing.T) {
	dir := t.TempDir()
	path := CapabilityCachePath(dir, "hardware.json")
	fr := newFakeRunner()
	fr.runFunc = func(_ context.Context, cmd Command) error {
		if argValue(cmd.Args, "-c:v") == "hevc_videotoolbox" {
			io.WriteString(cmd.Stderr, "Error opening encoder: Resource temporarily unavailable")
			return errors.New("exit status 1")
		}
		return errUnhandled
	}
	m := newDeferredManagerIn(t, fr, dir, WithHardwareCapabilityCache(path), testHardwareIdentity("GPU:driver1"))
	st, err := m.detectHardware(context.Background(), config.Transcode{}, nil, true, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	if st.hw.Name != AccelVideoToolbox || len(st.hw.Encoders) != 1 {
		t.Fatalf("unexpected detection: %+v", st.hw)
	}
	if !m.writeHardwareCache(st, hardwareInputKeys{full: "same"}) {
		t.Fatal("cache write failed")
	}
	_, record, err := ReadCapabilityCache[hardwareCacheResult](path, hardwareCacheVersion)
	if err != nil {
		t.Fatal(err)
	}
	if !record.Unsettled {
		t.Fatalf("temporary HEVC refusal saved as settled: %v", record.Devices[0].Hardware.Encoders)
	}
}

func TestPassingOpenCLBusyIsNotStoredAsUnsupported(t *testing.T) {
	fr := newFakeRunner()
	fr.hwaccels += "opencl\n"
	fr.filters += " .. tonemap_opencl V->V OpenCL tone mapping\n"
	fr.runFunc = func(_ context.Context, cmd Command) error {
		if argValue(cmd.Args, "-init_hw_device") == openCLDevice {
			io.WriteString(cmd.Stderr, "Resource temporarily unavailable")
			return errors.New("exit status 1")
		}
		return errUnhandled
	}
	dir := t.TempDir()
	path := CapabilityCachePath(dir, "hardware.json")
	m := newDeferredManagerIn(t, fr, dir, WithHardwareCapabilityCache(path), testHardwareIdentity("GPU:driver1"))
	st, err := m.detectHardware(context.Background(), config.Transcode{}, nil, true, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	if !m.writeHardwareCache(st, hardwareInputKeys{full: "same"}) {
		t.Fatal("cache write failed")
	}
	_, record, err := ReadCapabilityCache[hardwareCacheResult](path, hardwareCacheVersion)
	if err != nil {
		t.Fatal(err)
	}
	if result := record.Devices[0].Features.OpenCL; result != nil && !*result && !record.Unsettled {
		t.Fatal("temporary OpenCL refusal persisted as settled unsupported")
	}
}
