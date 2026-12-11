import type { createFakeServer } from "./server";

const QSV_GEN9_REASON =
  "Quick Sync is not supported on this Intel graphics generation in this build. Switch Hardware acceleration to VA-API.";

/**
 * Live hardware re-detection and POST /status/hwaccel/retest support for mock mode.
 * Pass `?hwaccel=gen9` to preview an Intel Gen9 (e.g. UHD 630) Linux Docker host
 * starting on Quick Sync and switching live to VA-API without a restart.
 */
export function installLiveHardwareMock(
  fake: ReturnType<typeof createFakeServer>,
  params: URLSearchParams,
): void {
  if (params.has("hostedHealth")) return;
  const preset = params.get("hwaccel");
  const gen9 = preset === "gen9";
  if (gen9) {
    fake.state.config.transcode = {
      ...fake.state.config.transcode,
      hwAccel: "qsv",
      vaapiDevice: "/dev/dri/renderD128",
    };
  }

  let testingUntil = 0;
  const snapshot = (): Record<string, unknown> => {
    const tc = fake.state.config.transcode ?? {};
    const mode = String(tc.hwAccel ?? "auto").toLowerCase() || "auto";
    const limit = Number(tc.maxTranscodes ?? 2);
    const device = String(tc.vaapiDevice || "/dev/dri/renderD128");
    const testing = Date.now() < testingUntil;

    if (gen9) {
      if (mode === "none") {
        return {
          os: "linux",
          arch: "amd64",
          ffmpeg: "8.0.1",
          videoEncoderLimit: limit,
          filtersProbed: true,
          ...(testing ? { testing: true } : {}),
          toneMap: ["zscale", "opencl"],
          colour: ["zscale", "colorspace", "scale"],
          hwaccel: { name: "none", encoders: ["libx264", "libx265"] },
          reason: "Hardware acceleration is turned off in settings.",
        };
      }
      if (mode === "qsv") {
        return {
          os: "linux",
          arch: "amd64",
          ffmpeg: "8.0.1",
          videoEncoderLimit: limit,
          filtersProbed: true,
          ...(testing ? { testing: true } : {}),
          toneMap: ["zscale", "opencl"],
          colour: ["zscale", "colorspace", "scale"],
          hwaccel: { name: "none", encoders: ["libx264", "libx265"] },
          reason: QSV_GEN9_REASON,
        };
      }
      if (mode === "vaapi" || mode === "auto") {
        return {
          os: "linux",
          arch: "amd64",
          vendor: "intel",
          ffmpeg: "8.0.1",
          videoEncoderLimit: limit,
          filtersProbed: true,
          ...(testing ? { testing: true } : {}),
          hardwareToneMap: true,
          toneMap: ["vaapi", "zscale"],
          colour: ["zscale", "colorspace", "scale"],
          hwaccel: {
            name: "vaapi",
            device,
            encoders: ["h264_vaapi", "hevc_vaapi"],
          },
          hardwareVerdicts: [
            {
              operation: "decode",
              codec: "hevc",
              profile: "Main 10",
              pixelFormat: "yuv420p10le",
              supported: true,
              testing: false,
            },
          ],
        };
      }
      return {
        os: "linux",
        arch: "amd64",
        ffmpeg: "8.0.1",
        videoEncoderLimit: limit,
        filtersProbed: true,
        ...(testing ? { testing: true } : {}),
        toneMap: ["zscale"],
        colour: ["zscale", "colorspace", "scale"],
        hwaccel: { name: "none", encoders: ["libx264", "libx265"] },
        reason: `NVIDIA NVENC could not start on this machine, so video conversion uses the CPU.`,
      };
    }

    if (mode === "none") {
      return {
        os: "darwin",
        arch: "arm64",
        ffmpeg: "8.0.1",
        videoEncoderLimit: limit,
        filtersProbed: true,
        ...(testing ? { testing: true } : {}),
        toneMap: ["zscale"],
        colour: ["zscale", "colorspace", "scale"],
        hwaccel: { name: "none", encoders: ["libx264", "libx265"] },
        reason: "Hardware acceleration is turned off in settings.",
      };
    }
    if (mode === "auto" || mode === "videotoolbox") {
      return {
        os: "darwin",
        arch: "arm64",
        ffmpeg: "8.0.1",
        videoEncoderLimit: limit,
        filtersProbed: true,
        ...(testing ? { testing: true } : {}),
        toneMap: ["videotoolbox"],
        colour: ["zscale", "colorspace", "scale"],
        hwaccel: {
          name: "videotoolbox",
          encoders: ["h264_videotoolbox", "hevc_videotoolbox"],
        },
        enhancement: {
          backend: "nvenc-ngx",
          available: false,
          reason: "An NVIDIA RTX GPU and NVEnc are required on this server.",
          active: 0,
        },
      };
    }
    const label =
      mode === "qsv" ? "Intel Quick Sync" : mode === "vaapi" ? "VA-API" : "NVIDIA NVENC";
    return {
      os: "darwin",
      arch: "arm64",
      ffmpeg: "8.0.1",
      videoEncoderLimit: limit,
      filtersProbed: true,
      ...(testing ? { testing: true } : {}),
      toneMap: ["zscale"],
      colour: ["zscale", "colorspace", "scale"],
      hwaccel: { name: "none", encoders: ["libx264", "libx265"] },
      reason: `${label} is unavailable on this machine, so video conversion uses the CPU.`,
    };
  };

  const original = fake.fetch;
  fake.fetch = async (input, init) => {
    const path = new URL(String(input), window.location.origin).pathname;
    if (path.endsWith("/status/hwaccel/retest") && init?.method === "POST") {
      testingUntil = Date.now() + 250;
      return Response.json({ ok: true });
    }
    if (path.endsWith("/config/transcode") && init?.method === "PUT") {
      const response = await original(input, init);
      if (response.ok) testingUntil = Date.now() + 250;
      return response;
    }
    if (path.endsWith("/status/hwaccel") && (!init?.method || init.method === "GET")) {
      return Response.json({ value: snapshot() });
    }
    const response = await original(input, init);
    if (path.endsWith("/dashboard")) {
      const body = await response.json();
      if (body?.sections) body.sections.hwaccel = snapshot();
      return Response.json(body);
    }
    return response;
  };
}
