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
STARTUP_SKIP_SEGMENTS = 2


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


def startup_cap(cap, viewer, viewers, events, failures, applied=None, first_fetch=None):
    """Check archived bytes against the setting time, separate from fetching time."""
    applied = applied or {}
    rows = [e for e in events if e.get("cap") == cap]
    setting = next((e for e in rows if e.get("event") == "quality_applied"), None)
    if setting is None:
        setting = applied or next((e for e in rows if e.get("event") == "join"), {})
    cutoff = utc(setting["utc"]) if setting.get("utc") else None
    fetched = {e["seq"]: e for e in rows if e.get("event") == "segment"}
    segments = {s["seq"]: s for s in viewer.get("segments", []) if s.get("videoFrames", 0) > 0}
    first = next(iter(segments), None)
    if first_fetch is None:
        first_fetch = next(iter(fetched.values()), {})
    first_fetch_time = utc(first_fetch["utc"]) if first_fetch.get("utc") else None
    observed_starts = [e for e in rows if e.get("event") in ("viewer_start", "first_advertised")]
    starts = next((e for e in observed_starts if e.get("firstSegment") == first), None)
    if starts is None:
        starts = next(iter(observed_starts), applied)
    start = starts.get("firstSegment", starts.get("firstSequence"))
    start_on_time = bool(starts.get("utc")) and cutoff is not None and first_fetch_time is not None and (
        cutoff <= utc(starts["utc"]) <= first_fetch_time
    )
    changes = [
        e for e in rows if e.get("event") == "bitrate_changed" and e.get("bitrateKbps") == cap
        and isinstance(e.get("firstSegment"), int) and cutoff is not None and e.get("utc") and utc(e["utc"]) >= cutoff
    ]

    # A fetch by any viewer before the cutoff proves that exact media payload existed.
    seen_before = {
        s["mediaSHA256"]
        for v in viewers.values() for s in v.get("segments", [])
        if cutoff is not None and s.get("mediaSHA256") and s.get("fetchedAt")
        and utc(s["fetchedAt"]) < cutoff
    }
    preexisting, published_after, buffered, violations = set(), set(), [], []
    for seq, segment in segments.items():
        publication = fetched.get(seq, {}).get("publishedAt")
        if cutoff is not None and publication:
            (preexisting if utc(publication) < cutoff else published_after).add(seq)
        elif segment.get("mediaSHA256") in seen_before:
            preexisting.add(seq)
        media_bytes, seconds = segment.get("mediaBytes"), segment.get("mediaSeconds")
        measured = media_bytes * 0.008 / seconds if media_bytes and seconds and seconds > 0 else None
        ceiling = cap * 2 if seq in preexisting else cap
        if measured is None or measured > ceiling:
            violations.append({"seq": seq, "measuredKbps": measured, "allowedKbps": ceiling, "publishedAt": publication})
        elif measured > cap:
            buffered.append(seq)
    if violations:
        failures.append(f"cap {cap} exceeded its verified media allowance or lacks byte evidence")
    exact_start = start_on_time and start == first
    start_proof = starts.get("event", "leased") if exact_start else None
    if not buffered and first is not None and not any(v["seq"] == first for v in violations):
        if start_proof is None and start_on_time and start == 0:
            start_proof = "leased-default"
        if start_proof is None and first_fetch_time is not None and any(
            e["firstSegment"] == first and utc(e["utc"]) <= first_fetch_time for e in changes
        ):
            start_proof = "matching-bitrate-change"
    if cutoff is None or first is None or first_fetch.get("seq") != first or start_proof is None:
        failures.append(f"cap {cap} lacks a matching cap timestamp, first fetched segment or observed start")
    if buffered and not exact_start:
        failures.append(f"cap {cap} used buffered over-cap media without its matching leased first segment")
    return {
        "cutoffUtc": setting.get("utc"), "leasedFirstSegment": start, "startProof": start_proof,
        "bufferedAboveCap": buffered,
        "capViolations": violations, "bitrateChanges": changes,
        "preexisting": sorted(preexisting), "publishedAfter": sorted(published_after),
    }


def playback_jumps(cap, viewer, events, startup=None):
    segments = {s["seq"]: s for s in viewer.get("segments", [])}
    unsupported, startup_skips = [], []
    for boundary in viewer.get("boundaries", []):
        gaps = [boundary[k] for k in ("videoGapSeconds", "audioGapSeconds") if boundary.get(k) is not None]
        if not any(abs(gap) > MAX_CLOCK_GAP_SECONDS for gap in gaps):
            continue
        before, after = boundary["before"], boundary["after"]
        left, right = segments.get(before, {}), segments.get(after, {})
        duration = max(left.get("mediaSeconds") or 0, right.get("mediaSeconds") or 0)
        evidence = any(
            e.get("event") == "startup_skip" and e.get("cap") == cap
            and e.get("before") == before and e.get("after") == after and e.get("skippedSegments") in (1, 2)
            for e in events
        )
        crosses_cutoff = startup and before in startup["preexisting"] and (
            after in startup["publishedAfter"] or any(before < e["firstSegment"] <= after for e in startup["bitrateChanges"])
        )
        if (
            startup and not startup_skips and (evidence or crosses_cutoff)
            and right.get("declaredDiscontinuity") is True and not boundary["sequenceGap"]
            and duration > 0 and min(gaps) >= -MAX_CLOCK_GAP_SECONDS
            and max(gaps) <= STARTUP_SKIP_SEGMENTS * duration + MAX_CLOCK_GAP_SECONDS
        ):
            startup_skips.append(boundary)
        else:
            unsupported.append(boundary)
    return unsupported, startup_skips


def check_case(media_path, event_path, policy="strict", startup_policy="strict"):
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
    first_frames = {}
    clock_gaps = {}
    startups = {}
    for cap in sorted(CAPS):
        v = viewers.get(cap, {})
        if v.get("firstProgrammeMarker") is None:
            failures.append(f"cap {cap} did not decode a programme frame")
        first = next((s for s in v.get("segments", []) if s.get("videoFrames", 0) > 0), {})
        first_rate = first.get("publishedKbps")
        first_frames[cap] = {
            "seq": first.get("seq"), "height": first.get("height"), "publishedKbps": first_rate,
            "firstDecodableFetchSeconds": v.get("firstDecodableFetchSeconds"),
        }
        startup = None
        if cap > 0:
            if startup_policy == "buffered-2x":
                startup = startups[cap] = startup_cap(cap, v, viewers, events, failures)
            elif first and (first_rate is None or first_rate > cap):
                failures.append(f"cap {cap} was not honored in its first decoded segment")
        if any("error" in s for s in v.get("segments", [])) or any(b["sequenceGap"] for b in v.get("boundaries", [])):
            failures.append(f"cap {cap} has incomplete archived media")
        jumps, bounded = playback_jumps(cap, v, events, startup)
        if startup is not None:
            startup["boundedPlaybackSkips"] = bounded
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
    processor_share = policy != "strict"
    if processor_share and not on_full:
        failures.append("this processor-only policy requires cap 3000 to share full")
    if not processor_share and (on_full or any(s["height"] < 1080 for s in settled_media[0])):
        failures.append("the full 1080p or 4K rendition must stay separate from cap 3000")
    small_caps = SMALL if limit == 2 and not on_full else {2500, 2000}
    expected_steady = 3 if limit == 3 and not on_full else 2
    if len(settled) < 2 or any(e["count"] != expected_steady for e in settled):
        failures.append(f"expected {expected_steady} physical encoders after settling")
    if processor_share and peak_joining != 2:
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
        failures.append("cap 3000 did not receive its distinct step at the three-slot limit")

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
        if policy == "cpu-720-baseline-share" and limit == 2 and disposition != "capacity_refused":
            failures.append("two occupied processor-only slots should return the beta 9 playback-capacity response")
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
    if processor_share:
        restored = next((s for s in late_programme if s.get("height") == shared_full_height and (s.get("publishedKbps") or 0) > 3000), None)
        if restored is None or rate(late_programme) is None or rate(late_programme) <= 3000:
            failures.append(f"no decoded {shared_full_height}p media above the shared 3000 kbps after departure and settling")

    return {
        "sha": case["sha"], "policy": policy, "startupPolicy": startup_policy,
        "limit": limit, "trial": trial, "reverse": case["reverse"],
        "actualArrivalOrder": joins, "channelJoinPeak": peak_joining, "physicalPeak": peak,
        "settledPhysicalSamples": len(settled), "settledEncoderFlags": settled[-1].get("encoders", []) if settled else [],
        "chargedSlotPeak": max(charged, default=None),
        "firstMediaByCap": first_frames,
        "startupByCap": startups,
        "settledKbpsByCap": settled_rates, "vod": vod, "fullKbpsAfterDeparture": rate(returned),
        "settledHeightsByCap": {cap: sorted({s["height"] for s in rows}) for cap, rows in settled_media.items()},
        "clockGapsByCap": clock_gaps,
        "fullFirstSettledAfterDeparture": late_programme[0] if late_programme else None,
        "fullFirstRestoredMedia": restored, "failures": failures,
    }


def check_plex_case(media_path, event_path, wire_path, startup_policy="strict"):
    media = json.loads(media_path.read_text())
    events = read_events(event_path)
    wire = json.loads(wire_path.read_text())
    case = next(e for e in events if e.get("event") == "case")
    failures = []
    if case.get("plex") is not True or case.get("limit") != 2 or case.get("trial") != "default":
        failures.append("the Plex case requires the native client and a normal two-slot server")
    if (
        wire.get("client") != "Plex"
        or wire.get("stage") not in ("tune", "decision", "start")
        or wire.get("maxHeight") != 720
        or wire.get("maxBitrateKbps") != 4000
    ):
        failures.append("the wire capture does not establish a native Plex 720p/4000 cap")
    phases = {e["phase"]: utc(e["utc"]) for e in events if e.get("event") == "phase"}
    viewers = {v["requestedCapKbps"]: v for v in media["viewers"]}
    first_media = {
        cap: next((s for s in viewers.get(cap, {}).get("segments", []) if s.get("videoFrames", 0) > 0), None)
        for cap in (0, 4000)
    }
    plex_first = first_media[4000]
    plex_first_fetch = next((e for e in events if e.get("event") == "segment" and e.get("cap") == 4000), {})
    applied = wire.get("applied") or {}
    sessions = wire.get("sessions") or {
        "tune": wire.get("tuneSession"),
        "decision": wire.get("decisionSession"),
        "start": wire.get("startSession"),
        "media": wire.get("firstMediaSession") or wire.get("session"),
    }
    plex_session = sessions.get("tune")
    application_proven = False
    if (
        plex_first is not None and plex_first_fetch.get("utc") and plex_first_fetch.get("seq") == plex_first["seq"]
        and plex_session and plex_session == sessions.get(wire.get("stage")) == sessions.get("media") == applied.get("session")
        and sessions.get("start", plex_session) in (None, plex_session)
        and applied.get("maxHeight") == 720 and applied.get("maxBitrateKbps") == 4000
        and isinstance(applied.get("firstSequence"), int) and 0 <= applied["firstSequence"] <= plex_first["seq"]
        and applied.get("utc")
    ):
        application_proven = utc(applied["utc"]) <= utc(plex_first_fetch["utc"])
    if not application_proven:
        failures.append("no observed cap application and leased sequence before Plex's first media on the same session")
    startup = None
    if startup_policy == "buffered-2x":
        startup = startup_cap(4000, viewers.get(4000, {}), viewers, events, failures, applied, plex_first_fetch)
    physical = [e for e in events if e.get("event") == "physical" and e.get("phase") != "closed"]
    if not physical or any(e["count"] > 2 or e["count"] != len(set(e["pids"])) or e["limit"] != 2 for e in physical):
        failures.append("physical evidence must count at most two encoders throughout")
    if any(e.get("charged") is not None and e["charged"] > 2 for e in physical):
        failures.append("charged slots exceeded the configured limit")
    observations = {}
    sampled_pids = {}
    for phase, count in (("pair_joined", 1), ("vod", 2)):
        if phase not in phases:
            failures.append(f"missing {phase} observation window")
            continue
        start = phases[phase]
        until = min((stamp for stamp in phases.values() if stamp > start), default=float("inf"))
        rows = [e for e in physical if start + SETTLE_SECONDS <= utc(e["utc"]) < until]
        if len(rows) < 2 or any(e["count"] != count for e in rows):
            failures.append(f"{phase} did not settle at {count} physical encoders")
        if any(e.get("charged") is not None and e["charged"] != e["count"] for e in rows):
            failures.append(f"{phase} charged slots disagree with its settled physical encoder count")
        sampled_pids[phase] = set.intersection(*(set(e["pids"]) for e in rows)) if rows else set()
        observations[phase] = {}
        for cap in (0, 4000):
            samples = captured_between(viewers.get(cap, {}), phases, phase, SETTLE_SECONDS)
            observed = rate(samples)
            observations[phase][cap] = {"measuredKbps": observed, "segments": len(samples)}
            if len(samples) < 2 or observed is None or observed > 4000 or any(
                s.get("height") != 720 or not s.get("videoFrames") or "error" in s for s in samples
            ):
                failures.append(f"the {cap} viewer lacks continuous decoded 720p media within 4000 kbps during {phase}")
    if not sampled_pids.get("pair_joined", set()) & sampled_pids.get("vod", set()):
        failures.append("no stable channel encoder served both clients before and during VOD")
    for cap in (0, 4000):
        viewer = viewers.get(cap, {})
        first = first_media[cap]
        if cap == 4000 and (
            first is None or first.get("height") != 720 or (first.get("publishedKbps") or 0) <= 0
            or (startup_policy == "strict" and first["publishedKbps"] > 4000)
        ):
            failures.append("Plex's first decodable media was outside its picture or bitrate allowance")
        jumps, bounded = playback_jumps(cap, viewer, events, startup if cap == 4000 else None)
        if cap == 4000 and startup is not None:
            startup["boundedPlaybackSkips"] = bounded
        if viewer.get("firstProgrammeMarker") is None or jumps or any(b["sequenceGap"] for b in viewer.get("boundaries", [])):
            failures.append(f"the {cap} viewer lacks first picture or clean clock continuity")
    request = next((e for e in events if e.get("event") == "vod_request" and e.get("cap") == -1), {})
    outcome = next((e for e in reversed(events) if e.get("event") == "vod_outcome"), {})
    vod = viewers.get(-1, {})
    if request.get("forced") is not True or request.get("maxBitrate") != 1_000_000 or outcome.get("pathKind") != "transcode" or vod.get("firstDecodableSegment") is None:
        failures.append("no real forced movie transcode with decodable media")
    return {
        "sha": case["sha"], "limit": case["limit"], "wire": wire, "startupPolicy": startup_policy, "startup": startup,
        "capAppliedBeforeFirstMedia": application_proven, "firstMediaByCap": first_media,
        "firstPlexSegmentFetch": plex_first_fetch,
        "stablePids": {phase: sorted(pids) for phase, pids in sampled_pids.items()},
        "simultaneousChannelMedia": observations, "vodOutcome": outcome,
        "vodFirstDecodableFetchSeconds": vod.get("firstDecodableFetchSeconds"), "failures": failures,
    }


def check_late_join_http(event_path):
    """Check repeated 0/3000 HTTP attempts using per-attempt payload matches."""
    events = read_events(event_path)
    starts = [i for i, e in enumerate(events) if e.get("event") == "case"]
    if not starts:
        return [{"failures": ["no HTTP late-join attempts captured"]}]
    changes = [
        (utc(e["time"].split()[0].removeprefix("time=")), e["fields"])
        for e in events if e.get("event") == "decision" and e.get("msg") == "channel bitrate changed"
        and e.get("fields", {}).get("bitrate_kbps") == "3000"
    ]
    return [
        check_late_join_attempt(events[first:last], changes)
        for first, last in zip(starts, starts[1:] + [len(events)])
    ]


def check_late_join_attempt(events, changes):
    case, cap = events[0], 3000
    limited = [e for e in events if e.get("cap") == cap]
    join = next((e for e in limited if e.get("event") == "join"), None)
    fetches = [e for e in limited if e.get("event") == "segment"]
    details = {"label": case["label"], "sha": case["sha"], "limit": case["limit"]}
    failures = []
    if join is None or not fetches:
        return {**details, "failures": ["missing capped join or HTTP media"]}

    cutoff = utc(join["utc"])
    first = fetches[0]
    advertised = next((e for e in limited if e.get("event") == "first_advertised"), {})
    first_fetch = utc(first["utc"])
    if advertised.get("firstSegment") != first["seq"] or not cutoff <= utc(advertised["utc"]) <= first_fetch:
        failures.append("first fetched segment does not match the initial capped playlist")
    first_media_ms = next((e["elapsed"] * 1000 for e in limited if e.get("event") == "firstMedia"), None)
    if first_media_ms is None:
        failures.append("first HTTP media timing is missing")

    # The other viewer may fetch a shared segment later. Match across the entire
    # attempt, while using the actual timestamp to decide whether it existed yet.
    running = {
        (e["container"], e["sha256"]): e
        for e in events if e.get("event") == "segment" and e.get("cap") == 0 and e.get("sha256")
    }
    mapped, preexisting_rates, remaining_rates = [], [], []
    for media in fetches:
        original = running.get((media.get("container"), media.get("sha256")))
        if original is None or original["size"] != media["size"] or original["duration"] != media["duration"]:
            failures.append(f"public sequence {media['seq']} has no exact running-viewer payload match")
            continue
        if media.get("sourceSeq", original["seq"]) != original["seq"] or media.get("observedAt", original["utc"]) != original["utc"]:
            failures.append(f"public sequence {media['seq']} disagrees with its payload provenance")
        mapped.append((media, original["seq"]))
        preexisting = utc(original["utc"]) < cutoff
        size, duration = media["size"], media["duration"]
        if size <= 0 or duration <= 0:
            failures.append(f"public sequence {media['seq']} has invalid size or duration")
            continue
        kbps = size * 0.008 / duration
        (preexisting_rates if preexisting else remaining_rates).append(kbps)
        if kbps > (2 * cap if preexisting else cap):
            failures.append(f"public sequence {media['seq']} exceeds its media allowance")

    changed = [live for at, live in changes if cutoff <= at <= utc(fetches[-1]["utc"])]
    marked = [(media, src) for media, src in mapped if media.get("discontinuity") is True]
    if len(changed) != 1 or len(marked) != 1 or int(changed[0]["segment"]) != marked[0][1]:
        failures.append("the configured bitrate drop does not match one marked source boundary")
    skipped = 0
    for (before, previous), (after, current) in zip(mapped, mapped[1:]):
        missing = current - previous - 1
        if after["seq"] != before["seq"] + 1 or missing < 0 or missing > STARTUP_SKIP_SEGMENTS:
            failures.append(f"invalid sequence transition {before['seq']} to {after['seq']}")
        elif missing and after.get("discontinuity") is not True:
            failures.append(f"unmarked skipped source media before sequence {after['seq']}")
        else:
            skipped += missing
    return {
        **details, "transport": first["container"], "firstPublicSequence": first["seq"],
        "firstFetchMs": round((first_fetch - cutoff) * 1000, 3), "firstMediaMs": first_media_ms,
        "matchedPayloads": len(mapped), "capturedPayloads": len(fetches),
        "preexistingPeakKbps": max(preexisting_rates, default=None),
        "peakKbpsWithoutPrejoinProof": max(remaining_rates, default=None),
        "configuredRateChange": changed, "markedPublicSequences": [media["seq"] for media, _ in marked],
        "skippedSourceSegments": skipped, "decodedClockContinuity": None, "failures": failures,
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--case", nargs=2, action="append", default=[], type=Path, metavar=("MEDIA_JSON", "EVENTS"))
    parser.add_argument("--plex-case", nargs=3, action="append", default=[], type=Path, metavar=("MEDIA_JSON", "EVENTS", "WIRE_JSON"))
    parser.add_argument("--late-join-http", action="append", default=[], type=Path, metavar="EVENTS")
    parser.add_argument("--policy", choices=("strict", "cpu-baseline-share", "cpu-720-baseline-share"), default="strict")
    parser.add_argument("--startup-policy", choices=("strict", "buffered-2x"), default="strict")
    args = parser.parse_args()
    if not (args.case or args.plex_case or args.late_join_http):
        parser.error("provide at least one --case, --plex-case or --late-join-http")
    runs = [check_case(media, events, args.policy, args.startup_policy) for media, events in args.case]
    plex = [check_plex_case(media, events, wire, args.startup_policy) for media, events, wire in args.plex_case]
    late_http = [run for events in args.late_join_http for run in check_late_join_http(events)]
    orders = defaultdict(set)
    for run in runs:
        orders[run["sha"], run["limit"], run["trial"], run["vod"]["requested"]].add(run["reverse"])
    incomplete = [
        {"sha": sha, "limit": limit, "trial": trial, "vod": vod}
        for (sha, limit, trial, vod), seen in orders.items() if seen != {False, True}
    ]
    report = {"runs": runs, "missingMatchedOrder": incomplete, "plex": plex}
    if args.late_join_http:
        report["lateJoinHttp"] = late_http
    print(json.dumps(report, indent=2))
    return 1 if incomplete or any(run["failures"] for run in runs + plex + late_http) else 0


if __name__ == "__main__":
    raise SystemExit(main())
