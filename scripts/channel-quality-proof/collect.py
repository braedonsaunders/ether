#!/usr/bin/env python3
"""Report per-viewer evidence from the Vela admission harness's saved media."""

import argparse
from collections import defaultdict
import hashlib
import json
from pathlib import Path
import re
import subprocess

from fixture import source_marker


def read_events(path):
    if path is None:
        return []
    decoder = json.JSONDecoder()
    contents = path.read_text()
    events = []
    pos = 0
    while pos < len(contents):
        if contents[pos].isspace():
            pos += 1
            continue
        event, pos = decoder.raw_decode(contents, pos)
        events.append(event)
    return events


def invoke(tool, args):
    return subprocess.run([tool, "-v", "error", *args], capture_output=True, timeout=40, check=True).stdout


def media_number(value):
    return None if value in (None, "N/A") else float(value)


def span(packets):
    samples = []
    for packet in packets:
        start = media_number(packet.get("dts_time"))
        if start is not None:
            samples.append((start, media_number(packet.get("duration_time")) or 0))
    if not samples:
        return None
    return {
        "startDts": round(samples[0][0], 6),
        "endDts": round(max(start + duration for start, duration in samples), 6),
        "maxPacketSeconds": max(duration for _, duration in samples),
        "dtsRegressions": sum(b[0] < a[0] for a, b in zip(samples, samples[1:])),
    }


def markers(rgb, packets):
    tags = [source_marker(rgb[i:i + 3]) for i in range(0, len(rgb), 3)]
    pts = sorted(p for packet in packets if (p := media_number(packet.get("pts_time"))) is not None)
    frame_times = pts if len(pts) == len(tags) else [None] * len(tags)
    return [
        {"marker": tag, "firstFrame": n, "firstPts": frame_times[n]}
        for n, tag in enumerate(tags) if n == 0 or tag != tags[n - 1]
    ]


def segment(path, event):
    doc = json.loads(invoke("ffprobe", [
        "-protocol_whitelist", "file,pipe", "-show_streams", "-show_packets",
        "-show_entries", "stream=index,codec_name,codec_type,width,height:packet=stream_index,pts_time,dts_time,duration_time",
        "-of", "json", str(path),
    ]))
    video = next((s for s in doc["streams"] if s["codec_type"] == "video"), None)
    audio = next((s for s in doc["streams"] if s["codec_type"] == "audio"), None)
    if video is None:
        raise ValueError("segment has no video stream")
    by_stream = defaultdict(list)
    for packet in doc.get("packets", []):
        by_stream[packet["stream_index"]].append(packet)
    video_packets = by_stream[video["index"]]
    w, h = video["width"], video["height"]
    # Same patch as fixture.py inspect, sampled for every decoded frame.
    x, y = (w * 5 // 128) * 2, (h * 7 // 160) * 2
    args = [
        "-nostdin", "-xerror", "-threads", "2", "-protocol_whitelist", "file,pipe", "-i", str(path),
        "-map", "0:v:0", "-an", "-sn", "-filter_threads", "1", "-vf", f"crop=16:16:{x}:{y},scale=1:1",
        "-fps_mode", "passthrough", "-pix_fmt", "rgb24", "-f", "rawvideo", "pipe:1",
    ]
    if audio is not None:
        args.extend(["-map", "0:a:0", "-f", "null", "-"])
    rgb = invoke("ffmpeg", args)
    if not rgb or len(rgb) % 3 != 0:
        raise ValueError("segment produced no complete video frame")
    video_time = span(video_packets)
    audio_time = span(by_stream[audio["index"]]) if audio else None
    segment_seconds = event.get("durationSeconds")
    if not segment_seconds and video_time:
        segment_seconds = video_time["endDts"] - video_time["startDts"]
    init_bytes = event.get("initBytes", 0)
    media_bytes = path.stat().st_size - init_bytes
    if media_bytes <= 0 or ("size" in event and media_bytes != event["size"]):
        raise ValueError("archive size differs from the fetched init and segment bytes")
    expected_init = event.get("init")
    with path.open("rb") as stream:
        if expected_init:
            actual_init = hashlib.sha256(stream.read(init_bytes)).hexdigest()
            if not actual_init.startswith(expected_init):
                raise ValueError("archived init digest differs from the fetched init")
        else:
            stream.seek(init_bytes)
        media_hash = hashlib.file_digest(stream, "sha256").hexdigest()
    return {
        "codec": video["codec_name"], "width": w, "height": h,
        "videoFrames": len(rgb) // 3, "audioCodec": audio["codec_name"] if audio else None,
        "markerRuns": markers(rgb, video_packets), "video": video_time, "audio": audio_time,
        "init": expected_init, "declaredDiscontinuity": event.get("discontinuity"),
        "mediaBytes": media_bytes, "mediaSeconds": segment_seconds, "mediaSHA256": media_hash,
        "publishedKbps": round(media_bytes * 0.008 / segment_seconds) if segment_seconds and segment_seconds > 0 else None,
        "fetchedAfterTuneSeconds": event.get("elapsed"), "fetchedAt": event.get("utc"),
    }


def boundaries(segments):
    result = []
    for a, b in zip(segments, segments[1:]):
        check = {"before": a["seq"], "after": b["seq"], "sequenceGap": b["seq"] - a["seq"] - 1}
        if "error" not in a and "error" not in b:
            check["initChanged"] = a["init"] != b["init"] if a["init"] and b["init"] else None
            for track in ("video", "audio"):
                old, new = a[track], b[track]
                if old and new:
                    check[track + "GapSeconds"] = round(new["startDts"] - old["endDts"], 6)
        result.append(check)
    return result


def collect(directory, events):
    per_viewer = defaultdict(list)
    logs = {(e["cap"], e["seq"]): e for e in events if e.get("event") == "segment"}
    for path in sorted(directory.iterdir()):
        match = re.fullmatch(r"(\d+|vod)-(\d+)\.seg", path.name)
        if not match or not path.is_file():
            continue
        label, number = match.groups()
        cap, seq = -1 if label == "vod" else int(label), int(number)
        try:
            facts = segment(path.resolve(), logs.get((cap, seq), {}))
        except (OSError, ValueError, subprocess.SubprocessError) as err:
            facts = {"error": type(err).__name__ if isinstance(err, subprocess.SubprocessError) else str(err)}
        per_viewer[cap].append({"seq": seq, **facts})
    for cap, seq in logs:
        if not any(s["seq"] == seq for s in per_viewer[cap]):
            per_viewer[cap].append({"seq": seq, "error": "logged segment is absent from archive"})
    for event in events:
        if event.get("event") == "join":
            per_viewer[event["cap"]]
    if not per_viewer:
        raise ValueError("no viewer joins or CAP-SEQ.seg files found")

    viewers = []
    for cap, segments in sorted(per_viewer.items()):
        segments.sort(key=lambda s: s["seq"])
        good = [s for s in segments if "error" not in s]
        first = good[0] if good else {}
        programme = next((
            {"seq": s["seq"], "fetchedAfterTuneSeconds": s["fetchedAfterTuneSeconds"], **mark}
            for s in good for mark in s["markerRuns"] if mark["marker"] != "unknown"
        ), None)
        viewers.append({
            "requestedCapKbps": cap, "firstDecodableSegment": first.get("seq"),
            "firstDecodableFetchSeconds": first.get("fetchedAfterTuneSeconds"),
            "firstProgrammeMarker": programme,
            "requestErrors": [
                {"stage": e.get("api"), "status": e.get("status"), "code": e.get("code")}
                for e in events if e.get("cap") == cap and e.get("event") == "request_error"
            ],
            "segments": segments, "boundaries": boundaries(segments),
        })
    return {"viewers": viewers}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("directory", type=Path, help="harness run directory containing CAP-SEQ.seg")
    parser.add_argument("--events", type=Path, help="recorded JSON events with fetch time, size and init digest")
    args = parser.parse_args()
    report = collect(args.directory, read_events(args.events))
    print(json.dumps(report, indent=2))
    if any("error" in s for v in report["viewers"] for s in v["segments"]):
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
