package transcode

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// What a driver or a library prints decides nothing. FFmpeg's own errors, a missing
// picture and an error code do, whatever a driver prints beside them.
func TestDecodeCheckGoesByFFmpegsOwnWords(t *testing.T) {
	const amdgpu = "amdgpu: os_same_file_description couldn't determine if two DRM fds reference the same file description.\nIf they do, bad things may happen!\n"
	const libva = "libva info: VA-API version 1.22.0\nlibva info: Trying to open /usr/lib/x86_64-linux-gnu/dri/iHD_drv_video.so\nlibva info: va_openDriver() returns 0\n"
	const both = "frame=1\nprogress=continue\nframe=2\nprogress=end\n"
	const corrupt = "[vist#0:0/hevc @ 0x55d0c8] [dec:hevc @ 0x55d0f1] [fatal] corrupt decoded frame\n"
	for name, tc := range map[string]struct {
		said, progress string
		err            error
		no             string // empty: the card decodes it
		refused        bool   // the card has no decoder for it, so films don't try
	}{
		"nothing printed":               {progress: both},
		"an AMD card in a container":    {said: amdgpu, progress: both},
		"libva's banner":                {said: libva, progress: both},
		"a driver nobody has heard of":  {said: "newcard: error 7, ignored [error]: fallback\n", progress: both},
		"FFmpeg's error":                {said: "[hevc @ 0x55d0] [error] Failed to sync surface\n", progress: both, no: "Failed to sync surface"},
		"FFmpeg's error without a part": {said: "[error] Error while decoding\n", progress: both, no: "Error while decoding"},
		"driver and FFmpeg":             {said: amdgpu + libva + corrupt, progress: both, no: "corrupt decoded frame"},
		"driver's words without an end": {said: "amdgpu: waiting" + corrupt, progress: both, no: "corrupt decoded frame"},
		"one picture":                   {said: amdgpu, progress: "frame=1\nprogress=end\n", no: "made 1 of 2 pictures"},
		"no picture":                    {progress: "progress=end\n", no: "made 0 of 2 pictures"},
		"an error code":                 {said: amdgpu, progress: both, err: errors.New("exit status 1"), no: "bad things may happen"},
		"no decoder": {said: strings.Repeat(amdgpu, 5) + "[hevc @ 0x55d0] [error] No support for codec hevc profile 2.\n", err: errors.New("exit status 1"),
			no: "No support for codec", refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			good := main10ProbeRunner(nil)
			r := &fakeRunner{runFunc: func(ctx context.Context, cmd Command) error {
				if !hasHardwareDecode(cmd.Args) {
					return good.Run(ctx, cmd)
				}
				_, _ = io.WriteString(cmd.Stdout, tc.progress)
				_, _ = io.WriteString(cmd.Stderr, tc.said)
				return tc.err
			}}
			c := newDecodeProbeCache(r, "ffmpeg", "ffprobe", t.TempDir(), map[string]bool{"libx265": true})
			t.Cleanup(c.close)
			ok, reason := c.probe(t.Context(), sourceDecodeKey(core.HWAccel{Name: AccelVAAPI}, &main10DecodeSample))
			if ok != (tc.no == "") || !strings.Contains(reason, tc.no) {
				t.Errorf("the card decodes it: %v, %q; want a no with %q", ok, reason, tc.no)
			}
			if driverHasNoDecoder(reason) != tc.refused {
				t.Errorf("%q keeps films off the card: %v", reason, !tc.refused)
			}
		})
	}
}
