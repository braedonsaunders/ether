# Live TV channel quality proof

Run against the same Ether package and database shape as the release candidate. Use a disposable, isolated library and virtual channel. The inputs are generated from FFmpeg test patterns and sine tones.

## Build the inputs

Requires Python 3, FFmpeg with libx264 and ffprobe.

```sh
fixture_dir="$HOME/.scratch/tmp/channel-quality-proof"
python3 scripts/channel-quality-proof/fixture.py generate "$fixture_dir" --seconds 96
python3 scripts/channel-quality-proof/fixture.py inspect \
  "$fixture_dir/Channel.Quality.Aurora.2026.2160p.WEB-DL.H264.mkv" \
  --at 2 --expect-source native4k --expect-height 2160 --genuine-4k
```

Aurora has two versions under one title. The 1080p copy has a blue marker and a 440 Hz tone. The 2160p copy has a green marker, a 660 Hz tone, and a 3-pixel luma pattern that disappears when the picture passes through 1080p. Harbor is a separate 1080p title with a magenta marker and 880 Hz tone. Retain both Aurora versions. A strict manual release pin changes Auto selection, so use a separate control channel for explicit pin checks.

In a lab catalogue without synthetic title rows, explicitly match both Aurora files to the same disposable test movie and Harbor to a second movie. Use this fixture's actual 96 s item durations in the schedule, even when those catalogue rows carry different runtimes. Verify that the library shows two native versions before tuning, and that the 1080p files average under the ordinary CPU channel source envelope. The generated names and marker names are independent of the chosen lab title IDs.

For a 24-second decoder and delivery smoke fixture, generate with `--seconds 24` and then run:

```sh
ETHER_CHANNEL_QUALITY_FIXTURES="$fixture_dir" go test ./internal/livetv ./internal/playback \
  -run '^TestChannelQualityReal(DecoderDelivery|PinnedSourceRevision)$' -count=1 -v
```

The delivery smoke runs the real loopback decoder and HEVC encoder through a fixed-format boundary, and inspects both finished TS and fMP4. The pinned-source smoke uses the real file, playback loopback and FFmpeg decoder for the 2-second warm-up and 10-second timed sample. It replaces the file with one of identical size and mtime and checks that the old proof fails while the ordinary source stays open. The release-package checks below exercise automatic source selection and any working-format change.

## Timed scenarios

Schedule Aurora for 96 seconds, then Harbor for 96 seconds, repeating without interstitials. Disable tune-time filler on the fixture channel if the build provides that setting. Record wall time in UTC, media timestamps, and both source release IDs/revisions. Record the exact app, device, client capability set, host, encoder, and package SHA. Run at least 10 minutes per supported host and cross more than one programme change.

| Scenario | Clock and evidence | Pass |
| --- | --- | --- |
| Cold, both Aurora copies | Tune at T0 on an idle output with a 4K/HEVC-capable viewer. Record first baseline programme frame, trial start, end of the 2 s media warm-up, the end of the 10 s timed sample, handoff decision, and first genuine 4K segment. Check by T+45 s on a host expected to pass. | Baseline starts within its usual acquisition deadline and the optional trial adds zero wait. A qualifying run measures at least 1.5× decode plus 16 MiB fresh source bytes with at least 2 s of reads. Capture cue and marker on a 3840×2160 output. A 2160p stream missing the native luma pattern fails. Report elapsed T0 to genuine 4K separately from baseline startup. |
| Cold, 4K-only Aurora | Use a separate schedule with just the native file and no eligible substitute. Start at T0 with a verified 4K-capable output. Repeat with advanced readiness disabled. | Ready case shows the standard card while the optional trial runs, then the genuine 4K marker by the fixture checkpoint at T+45 s. Disabled or failed trial preserves the existing card or unavailability. |
| Programme boundary | From a proven Aurora airing, capture segments covering the 96 s boundary, counting wall time from the scheduled Aurora start. Archive at least two segments on each side and their exact init data. | Aurora remains the selected source through the last scheduled Aurora frame. Harbor's first programme frame carries the magenta marker and the scheduled media clock. Measure boundary error in frames. Once Harbor delivery is stable, use its published dimensions to verify the 1080p source ceiling. Require monotonic timestamps and playable first media on the new init. |
| Exact source invalidation | After a future Aurora copy earns proof, replace the file atomically with a same-size replacement at the same path between confirmation and handoff. Record old/new revision on the server. Repeat with an expired pass, changed decoder route, and a stall. | Previous proof is invalid at handoff. The ordinary source remains available and its blue marker survives. The invalid 4K revision never publishes. A successful new trial is required to use changed bytes. |
| Late capped viewer and return | With Aurora already at 4K, have a 480p-capped viewer join at T+35 s. Test with a spare encoder and with all upgrade slots occupied. Leave the capped viewer present until the next Aurora airing, then remove the cap at that airing's T+10 s. Compare at departure, 59 s later, and after 60 s plus one segment. | Spare path keeps the original viewer on UHD and gives the capped viewer valid 480p. Contention path opens the guaranteed lower rendition, moves at a segment boundary, and returns no earlier than the healthy hold. Each viewer retains chronological sequences and init/media ownership. Require native-marker 4K again where return is allowed. |
| Later 4K-capable viewer | Start a different output with only capped viewers. Add an uncapped 4K-capable viewer after 35 s. Stop all viewers, wait for that output to retire, then start cold with the UHD viewer. | Late viewer gets the best running picture and Console explains next-start eligibility. The next output is eligible for actual 4K after its source proof. |

T+45 s is the test checkpoint for an otherwise healthy cold run and is recorded as a separate result from tune latency. The optional acquisition and its failure path must preserve the existing 12 s ordinary-source acquisition budget. For advance trials, verify confirmation is complete at least 30 s before airtime where the stage uses that lead, and the pass is under 2 minutes old at the actual handoff.

For source detail, download the exact media segment using the viewer's own fixture session. For fMP4, prepend its matching init before inspection. Inspect the first stable UHD segment and known 1080p segments independently. Strip credentials from shared outputs.

```sh
python3 scripts/channel-quality-proof/fixture.py inspect captured.ts \
  --expect-source native4k --expect-height 2160 --genuine-4k
```

The native marker and true 4K stripe pattern are independent checks. A frame downscaled to 1080p then enlarged to 2160p still carries the green marker but fails the stripe assertion. Decode each capture through the transition with FFmpeg `-xerror` and compare decoded audio/video DTS and source markers. On clients, also log buffering, dropped/repeated frames, black/silent gaps, tune time and first genuine UHD frame. Compare with the previous beta on the same machine and settings.

## Client matrix

| Client | Real-play path | Save with results |
| --- | --- | --- |
| Plex | Tune the virtual channel through Live TV & DVR on the Plex client used by the release gate. Test a UHD-capable client and an explicit lower-quality client. | Playback Information, negotiated transport and codec, first content and first genuine UHD time, exact programme transition, and a baseline run on the same device. |
| Jellyfin | Open Live TV, tune the same channel, and set a lower playback maximum for the capped run. | Playback Info and whether Jellyfin remuxed/transcoded, incoming and final dimensions, selected transport, programme boundary, seek/rejoin and cap removal. |
| Vela | Tune through the Guide and run both Auto quality and an explicit capped setting. Keep a UHD viewer on the same output while changing the other viewer. | Vela playback diagnostics, claimed versus actual dimensions, revision history, discontinuity success and timing, dropped/repeated frames and sound continuity. |
| VLC | Open the fixture's M3U from the authorised Live TV endpoint and select the virtual channel. Check the advertised TS or HLS route as served, plus an fMP4 playlist capture if the selected client contract uses it. | VLC Codec Information, actual dimensions, stalls/corruption and audio around the boundary, low and high variants from independent authorised sessions. |

For HLS fMP4, a route change requires a discontinuity followed by a distinct init map, with stable consecutive media sequences and old listed data still fetchable. For TS, record the discontinuity when the codec configuration changes. For DASH, check the new Period, its correct init, and the prior Period's last segment. Record unsupported codec or device capability as such and show the actual lower-tier playback result.
