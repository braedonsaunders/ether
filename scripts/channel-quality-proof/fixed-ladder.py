#!/usr/bin/env python3
"""Check the shared Vela harness's fixed-ladder media and process evidence."""

import argparse
from collections import defaultdict
import datetime
import json
from pathlib import Path

from collect import read_events


CAPS = {0, 3000, 2500, 2000}
SMALL = CAPS - {0}
SETTLE_SECONDS = 8
RECOVERY_SECONDS = 60
MAX_CLOCK_GAP_SECONDS = 0.5


def utc(value):
    return datetime.datetime.fromisoformat(value.replace("Z", "+00:00")).timestamp()


def rate(segments):
    usable = [s for s in segments if s.get("mediaBytes") and (s.get("mediaSeconds") or 0) > 0]
    if usable:
        return round(sum(s["mediaBytes"] for s in usable) * 0.008 / sum(s["mediaSeconds"] for s in usable), 2)
    return None


def captured_between(viewer, phases, phase, settle=0):
    start = phases[phase]
    until = min((stamp for stamp in phases.values() if stamp > start), default=float("inf"))
    return [
        s for s in viewer.get("segments", [])
        if s.get("fetchedAt") and start + settle <= utc(s["fetchedAt"]) < until
    ]


def check_case(media_path, event_path, policy="strict"):
    media = json.loads(media_path.read_text())
    events = read_events(event_path)
    case = next(e for e in events if e.get("event") == "case")
    limit, trial = case["limit"], case["trial"]
    failures = []
    if limit not in (2, 3) or trial != "default":
        failures.append("the matched four-viewer gate requires a normal build with two or three slots")
    joins = [e["cap"] for e in events if e.get("event") == "join" and e["cap"] >= 0]
    first, last = (3000, 0) if case["reverse"] else (0, 3000)
    if len(joins) != 4 or joins[0] != first or joins[-1] != last or set(joins[1:-1]) != {2500, 2000}:
        failures.append(f"unexpected arrival order {joins}")
    phases = {e["phase"]: utc(e["utc"]) for e in events if e.get("event") == "phase"}
    joined_at = phases["four_joined"]
    joined_until = min((t for t in phases.values() if t > joined_at), default=float("inf"))
    physical = [e for e in events if e.get("event") == "physical" and e.get("phase") != "closed"]
    settled = [e for e in physical if joined_at + SETTLE_SECONDS <= utc(e["utc"]) < joined_until]
    peak = max((e["count"] for e in physical), default=None)
    peak_joining = max((e["count"] for e in physical if utc(e["utc"]) < joined_until), default=None)
    if not physical or peak > min(limit, 3):
        failures.append(f"peak encoder count {peak}, expected at most {min(limit, 3)}")
    if any(e["count"] != len(set(e["pids"])) or e["limit"] != limit for e in physical):
        failures.append("physical samples disagree with their PID counts or configured limit")
    charged = [e["charged"] for e in physical if e.get("charged") is not None]
    if charged and max(charged) > limit:
        failures.append("sampled charged slots exceed the configured limit")
    if any(e.get("charged") is not None and e["charged"] != e["count"] for e in settled):
        failures.append("settled physical encoders and charged slots disagree")

    viewers = {v["requestedCapKbps"]: v for v in media["viewers"]}
    settled_media = {}
    settled_rates = {}
    clock_gaps = {}
    for cap in sorted(CAPS):
        v = viewers.get(cap, {})
        if v.get("firstProgrammeMarker") is None:
            failures.append(f"cap {cap} did not decode a programme frame")
        if any("error" in s for s in v.get("segments", [])) or any(b["sequenceGap"] for b in v.get("boundaries", [])):
            failures.append(f"cap {cap} has incomplete archived media")
        jumps = [b for b in v.get("boundaries", []) if any(
            abs(b.get(track + "GapSeconds") or 0) > MAX_CLOCK_GAP_SECONDS for track in ("video", "audio")
        )]
        if jumps:
            clock_gaps[cap] = jumps
            failures.append(f"cap {cap} has an audio or video clock jump over {MAX_CLOCK_GAP_SECONDS:g} s")
        samples = captured_between(v, phases, "four_joined", SETTLE_SECONDS)
        valid = [s for s in samples if "error" not in s and s.get("videoFrames", 0) > 0]
        if len(valid) < 2 or len(valid) != len(samples):
            failures.append(f"cap {cap} lacks two decodable settled segments")
        settled_media[cap] = valid
        settled_rates[cap] = rate(valid)

    hashes = {cap: {s["mediaSHA256"] for s in media if s.get("mediaSHA256")} for cap, media in settled_media.items()}
    on_full = bool(hashes[0] & hashes[3000])
    shared_full_height = 1080 if policy == "cpu-baseline-share" else 720
    if policy != "strict" and not on_full:
        failures.append("this processor-only policy requires cap 3000 to share full")
    small_caps = SMALL if limit == 2 and not on_full else {2500, 2000}
    expected_steady = 3 if limit == 3 and not on_full else 2
    if len(settled) < 2 or any(e["count"] != expected_steady for e in settled):
        failures.append(f"expected {expected_steady} physical encoders after settling")
    if policy == "cpu-baseline-share" and peak_joining != 2:
        failures.append(f"processor baseline-share used {peak_joining} physical encoders before VOD, expected two")
    if on_full:
        if any(s["height"] != shared_full_height for cap in (0, 3000) for s in settled_media[cap]) or any(
            settled_rates[cap] is None or settled_rates[cap] > 3000 for cap in (0, 3000)
        ):
            failures.append(f"full and cap 3000 did not share {shared_full_height}p within 3000 kbps")
    elif limit == 3:
        if settled_rates[3000] is None or settled_rates[3000] > 3000 or any(s["height"] != 720 for s in settled_media[3000]):
            failures.append("cap 3000 did not receive a 720p rendition within its cap")
        if not any(len({enc.get("maxrate") for enc in e.get("encoders", []) if enc.get("maxrate")}) == 3 for e in settled):
            failures.append("no stable three-encoder sample records distinct configured bitrate peaks")
    for cap in sorted(small_caps):
        samples = settled_media[cap]
        if any(s["height"] != 720 for s in samples) or settled_rates[cap] is None or settled_rates[cap] > 2000:
            failures.append(f"cap {cap} did not settle on the 720p rendition within 2000 kbps")
    shared = set.intersection(*(hashes[cap] for cap in small_caps))
    if not shared:
        failures.append("the smaller rendition lacks a matching media segment across its viewers")
    if shared & hashes[0]:
        failures.append("full and smaller viewers received the same settled media")
    if expected_steady == 3 and shared & hashes[3000]:
        failures.append("cap 3000 shared the smaller media while a third encoder was charged")

    vod_media = viewers.get(-1, {})
    vod = {"requested": case.get("vod", False), "firstDecodableFetchSeconds": vod_media.get("firstDecodableFetchSeconds")}
    if vod["requested"]:
        request = next((e for e in events if e.get("event") == "vod_request" and e.get("cap") == -1), {})
        outcome = next((e for e in reversed(events) if e.get("event") == "vod_outcome"), {})
        status, code, path_kind = (outcome.get(k) for k in ("status", "code", "pathKind"))
        if request.get("forced") is not True or request.get("maxBitrate") != 1_000_000 or not outcome:
            failures.append("missing forced VOD request or outcome evidence")
        has_media = vod_media.get("firstDecodableSegment") is not None
        if has_media and path_kind == "transcode":
            if expected_steady == 3:
                disposition = "encoded_after_concession"
            else:
                disposition = "encoded_with_spare" if limit == 3 else "encoded_at_capacity"
        elif not has_media and status == 503 and code == "playback_capacity":
            disposition = "capacity_refused"
        elif not has_media and status == 202:
            disposition = "queued"
        else:
            disposition = "unverified"
        vod.update(status=status, code=code, pathKind=path_kind, disposition=disposition)
        if (limit == 3 and not disposition.startswith("encoded_")) or disposition == "unverified":
            failures.append("forced VOD outcome did not meet the configured capacity case")
        if disposition.startswith("encoded_"):
            if "vod" not in phases:
                failures.append("forced VOD lacks a simultaneous playback observation window")
            else:
                during = {cap: captured_between(viewers.get(cap, {}), phases, "vod", SETTLE_SECONDS) for cap in CAPS}
                if any(sum(s.get("videoFrames", 0) > 0 for s in rows) < 2 for rows in during.values()):
                    failures.append("forced VOD lacks two concurrent media segments for each existing viewer")
                vod["channelKbpsDuringVOD"] = {cap: rate(rows) for cap, rows in sorted(during.items())}
                for cap in sorted(SMALL):
                    ceiling = 2000 if disposition == "encoded_after_concession" or cap in small_caps else cap
                    observed = vod["channelKbpsDuringVOD"][cap]
                    height = shared_full_height if on_full and cap == 3000 else 720
                    if observed is None or observed > ceiling or any(s.get("height") != height for s in during[cap]):
                        failures.append(f"cap {cap} did not stay within {height}p/{ceiling} kbps during forced VOD")
                if disposition == "encoded_after_concession":
                    sub = [{s["mediaSHA256"] for s in during[cap] if s.get("mediaSHA256")} for cap in SMALL]
                    if not set.intersection(*sub):
                        failures.append("cap 3000 did not share the smaller rendition while VOD used the third slot")

    returned = captured_between(viewers.get(0, {}), phases, "return", SETTLE_SECONDS) if "return" in phases else []
    if returned and {s.get("height") for s in returned} != {s["height"] for s in settled_media[0]}:
        failures.append("full changed picture size after capped viewers left")
    late = captured_between(viewers.get(0, {}), phases, "return", RECOVERY_SECONDS) if "return" in phases else []
    late_programme = [s for s in late if any(m["marker"] != "unknown" for m in s.get("markerRuns", []))]
    if "departure" in phases:
        stopped = {e["cap"] for e in events if e.get("event") == "leave" and e.get("ok") is True}
        if not SMALL <= stopped:
            failures.append("not every capped viewer was stopped successfully before checking return")
        if len(late_programme) < 2:
            failures.append("the full viewer lacks two decoded programme segments after departure and settling")
    restored = None
    if policy == "cpu-baseline-share":
        restored = next((s for s in late_programme if s.get("height") == 1080 and (s.get("publishedKbps") or 0) > 3000), None)
        if restored is None or rate(late_programme) is None or rate(late_programme) <= 3000:
            failures.append("no decoded 1080p media above the shared 3000 kbps after departure and settling")

    return {
        "sha": case["sha"], "policy": policy, "limit": limit, "trial": trial, "reverse": case["reverse"],
        "actualArrivalOrder": joins, "channelJoinPeak": peak_joining, "physicalPeak": peak,
        "settledPhysicalSamples": len(settled), "settledEncoderFlags": settled[-1].get("encoders", []) if settled else [],
        "chargedSlotPeak": max(charged, default=None),
        "settledKbpsByCap": settled_rates, "vod": vod, "fullKbpsAfterDeparture": rate(returned),
        "settledHeightsByCap": {cap: sorted({s["height"] for s in rows}) for cap, rows in settled_media.items()},
        "clockGapsByCap": clock_gaps,
        "fullFirstSettledAfterDeparture": late_programme[0] if late_programme else None,
        "fullFirstRestoredMedia": restored, "failures": failures,
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--case", nargs=2, action="append", required=True, type=Path, metavar=("MEDIA_JSON", "EVENTS"))
    parser.add_argument("--policy", choices=("strict", "cpu-baseline-share"), default="strict")
    args = parser.parse_args()
    runs = [check_case(media, events, args.policy) for media, events in args.case]
    orders = defaultdict(set)
    for run in runs:
        orders[run["sha"], run["limit"], run["trial"], run["vod"]["requested"]].add(run["reverse"])
    incomplete = [
        {"sha": sha, "limit": limit, "trial": trial, "vod": vod}
        for (sha, limit, trial, vod), seen in orders.items() if seen != {False, True}
    ]
    print(json.dumps({"runs": runs, "missingMatchedOrder": incomplete}, indent=2))
    return 1 if incomplete or any(run["failures"] for run in runs) else 0


if __name__ == "__main__":
    raise SystemExit(main())
