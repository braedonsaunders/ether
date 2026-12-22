#!/usr/bin/env python3
"""Build original channel footage and verify its source markers after playout."""

import argparse
import json
import math
from pathlib import Path
import subprocess


CLIPS = {
    "baseline": ("Channel.Quality.Aurora.2026.1080p.WEB-DL.H264.mkv", 1920, 1080, "blue", 440, "1800k"),
    "native4k": ("Channel.Quality.Aurora.2026.2160p.WEB-DL.H264.mkv", 3840, 2160, "lime", 660, "24000k"),
    "next": ("Channel.Quality.Harbor.2026.1080p.WEB-DL.H264.mkv", 1920, 1080, "magenta", 880, "1800k"),
}

SDR_CLIPS = {
    "baseline": ("Channel.Quality.Aurora.2026.720p.WEB-DL.H264.mkv", 1280, 720, "blue", 440, "1800k"),
    "native1080": ("Channel.Quality.Aurora.2026.1080p.WEB-DL.H264.mkv", 1920, 1080, "yellow", 550, "18000k"),
    "next": ("Channel.Quality.Harbor.2026.1080p.WEB-DL.H264.mkv", 1920, 1080, "magenta", 880, "1800k"),
}

NEXT_PROGRAMME_CLIPS = {
    "baseline": SDR_CLIPS["baseline"],
    "native1080": ("Channel.Quality.Harbor.2026.1080p.WEB-DL.H264.mkv", 1920, 1080, "yellow", 550, "18000k"),
    "next": ("Channel.Quality.Harbor.2026.720p.WEB-DL.H264.mkv", 1280, 720, "magenta", 880, "1800k"),
}


def ffmpeg(*args, capture=False):
    return subprocess.run(
        ["ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "error", *map(str, args)],
        check=True,
        stdout=subprocess.PIPE if capture else None,
    ).stdout


def generate(dest, seconds, clips):
    dest.mkdir(parents=True, exist_ok=True)
    for role, (filename, w, h, color, tone, bitrate) in clips.items():
        mark_w, mark_h = 480 * w // 3840, 192 * h // 2160
        patch = f"color=c=gray:s={mark_w}x{mark_h}:r=30"
        if role == "native4k":
            patch = f"color=c=black:s={mark_w}x{mark_h}:r=30"
            pattern = "[1:v]drawgrid=w=3:h=192:t=1:c=white[patch]"
        else:
            pattern = "[1:v]null[patch]"
        graph = (
            f"{pattern};[0:v]drawbox=x={w//30}:y={h*8//135}:"
            f"w={w//12}:h={h*8//135}:color={color}:t=fill[tag];"
            f"[tag][patch]overlay={w*2//15}:{h*8//135},"
            "setparams=range=limited:color_primaries=bt709:color_trc=bt709:colorspace=bt709[video]"
        )
        ffmpeg(
            "-y", "-filter_complex_threads", "2",
            "-f", "lavfi", "-i", f"testsrc2=s={w}x{h}:r=30",
            "-f", "lavfi", "-i", patch,
            "-f", "lavfi", "-i", f"sine=frequency={tone}:sample_rate=48000",
            "-filter_complex", graph, "-map", "[video]", "-map", "2:a",
            "-t", seconds, "-c:v", "libx264", "-preset", "ultrafast", "-threads", "4",
            "-pix_fmt", "yuv420p", "-g", "30", "-sc_threshold", "0",
            "-b:v", bitrate, "-minrate", bitrate, "-maxrate", bitrate,
            "-bufsize", bitrate, "-x264-params", "nal-hrd=cbr:filler=1:colorprim=bt709:transfer=bt709:colormatrix=bt709",
            "-c:a", "aac", "-ac", "2", "-b:a", "128k", dest / filename,
        )
        print(f"{role}: {dest / filename}", flush=True)


def probe(path):
    result = subprocess.check_output([
        "ffprobe", "-v", "error", "-select_streams", "v:0",
        "-show_entries", "stream=width,height,codec_name", "-of", "json", str(path),
    ])
    return json.loads(result)["streams"][0]


def component(path, at, crop, pixel_format, scale=None):
    graph = f"crop={crop}"
    if scale:
        graph += f",scale={scale}"
    return ffmpeg(
        "-threads", "2", "-ss", at, "-i", path,
        "-an", "-sn", "-dn", "-filter_threads", "1", "-vf", graph,
        "-frames:v", "1", "-pix_fmt", pixel_format, "-f", "rawvideo", "-",
        capture=True,
    )


def source_marker(pixels):
    r, g, b = pixels
    if g > 145 and r < 100 and b < 100:
        return "native4k"
    if g > 145 and r > 145 and b < 100:
        return "native1080"
    if b > 145 and r > 145 and g < 100:
        return "next"
    if b > 145 and r < 100 and g < 100:
        return "baseline"
    return "unknown"


def inspect(path, at):
    video = probe(path)
    w, h = video["width"], video["height"]
    if abs(w * 9 - h * 16) > 16 or w < 640:
        raise ValueError(f"expected a complete 16:9 playout frame, got {w}x{h}")
    # Sample inside the source's color tag. Scaling and delivery codecs
    # preserve its dominant channels even when the output is capped.
    x = 2 * ((w * 5 // 64) // 2)
    y = 2 * ((h * 7 // 80) // 2)
    pixels = component(path, at, f"16:16:{x}:{y}", "rgb24", "1:1")
    if len(pixels) != 3:
        raise ValueError("no complete marker frame at that timestamp")
    result = {**video, "sourceMarker": source_marker(pixels), "rgb": list(pixels), "nativeStripeAmplitude": None}
    if (w, h) == (3840, 2160):
        # Keep the original samples. Measuring energy at a 3 px period
        # distinguishes the native chart from the same chart reduced to
        # 1080p and upscaled back to a 2160p delivery frame.
        stripes = component(path, at, "384:128:560:160", "gray")
        if len(stripes) != 384 * 128:
            raise ValueError("incomplete native stripe patch")
        phase = [sum(stripes[p::3]) / (len(stripes) // 3) for p in range(3)]
        amplitude = math.hypot(phase[0] - (phase[1] + phase[2]) / 2, (phase[1] - phase[2]) * math.sqrt(3) / 2) / 3
        result["nativeStripeAmplitude"] = round(amplitude, 2)
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    create = commands.add_parser("generate")
    create.add_argument("directory", type=Path)
    create.add_argument("--seconds", type=int, default=96)
    suites = {"uhd": CLIPS, "sdr": SDR_CLIPS, "next-programme": NEXT_PROGRAMME_CLIPS}
    create.add_argument("--suite", choices=suites, default="uhd")
    check = commands.add_parser("inspect")
    check.add_argument("media", type=Path)
    check.add_argument("--at", default="0")
    check.add_argument("--expect-source", choices=CLIPS.keys() | SDR_CLIPS.keys())
    check.add_argument("--expect-height", type=int)
    check.add_argument("--expect-codec")
    check.add_argument("--genuine-4k", action="store_true")
    args = parser.parse_args()
    if args.command == "generate":
        if args.seconds < 3:
            parser.error("--seconds must be at least 3")
        generate(args.directory, args.seconds, suites[args.suite])
        return
    result = inspect(args.media, args.at)
    print(json.dumps(result, sort_keys=True))
    if args.expect_source and result["sourceMarker"] != args.expect_source:
        raise SystemExit(f"expected source marker {args.expect_source}")
    if args.expect_height and result["height"] != args.expect_height:
        raise SystemExit(f"expected height {args.expect_height}")
    if args.expect_codec and result["codec_name"] != args.expect_codec:
        raise SystemExit(f"expected codec {args.expect_codec}")
    if args.genuine_4k and (result["sourceMarker"] != "native4k" or (result["nativeStripeAmplitude"] or 0) < 25):
        raise SystemExit("the genuine 4K source and native-resolution stripe detail were not both visible")


if __name__ == "__main__":
    main()
