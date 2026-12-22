# Fixed-picture library channel proof

Use the Lab Verifier's canonical Vela harness on the published baseline and the exact candidate. Keep the same limits, host, device capabilities, first-programme file, and schedule. Run both arrival orders with the 2500 and 2000 kbps joins concurrent. Record fetch timing and client-rendered first programme frame separately.

```sh
python3 -B scripts/channel-quality-proof/fixture.py generate "$fixture_dir" \
  --suite next-programme --seconds 96
```

Aurora has a blue native 720p source. Harbor has a yellow native 1080p file at 18 Mbps and a magenta ordinary 720p copy. Schedule Aurora for 96 seconds, then Harbor for 96 seconds. Start the channel at Aurora's scheduled start. With a stored speed result permitting 1080p, the first published Aurora image should already be 1080p. Harbor should start from its native copy at the scheduled boundary, while the published size, frame rate, and codec stay fixed. Record the opened source ID and the exact media markers. Repeat with early Harbor acquisition refused and require the magenta fallback at the same boundary.

This fixture proves source identity and the published picture independently. For the release claim, repeat using an existing debrid-only test library under the Lab Verifier. Run the approved Plex, Jellyfin, Vela, and VLC paths and compare visible first tune with the published baseline. Record a case in which the ordinary copy must open because the better copy missed its window.

## Four-viewer admission

Use the normal build at two and three configured encoder slots. Uncapped gets the full fixed picture. At three slots, the 3000 kbps viewer gets its own 720p/3000 rendition when needed. If the full rendition is already 720p/3000, both viewers can share it. The 2500 and 2000 kbps viewers share 720p/2000. At two slots, the 3000 viewer shares a running rendition within its cap.

Three is the physical maximum at the higher limit. At the two-slot limit the peak is two. The process sampler must include FFmpeg encoder PIDs and rate flags. The viewer captures must demonstrate coalescing with matching media payloads. When forced VOD needs an occupied third slot, its video encode must publish and every existing viewer must keep receiving playable media within its cap, including the 3000 viewer on the smaller rendition. Record a capacity refusal or queue separately at the two-slot limit. Preserve the full viewer's size while bitrate changes or capped viewers leave.

```sh
python3 -B scripts/channel-quality-proof/collect.py run-CASE --events CASE.jsonl >CASE.media.json
python3 -B scripts/channel-quality-proof/fixed-ladder.py \
  --case uncapped-first.media.json uncapped-first.jsonl \
  --case capped-first.media.json capped-first.jsonl
```

Keep the configured FFmpeg rate flags separate from the measured media rates. When exact charged-slot telemetry is unavailable, preserve the null value and the real process evidence.

## Qualified 4K source and fixed picture

Generate the `uhd` suite or reuse its pinned clips. The 1080p blue ordinary
copy starts first, and the later programme selects the native 3840×2160 green
pattern. Its three-pixel stripe detail must survive both TS and fMP4. In a
separate run, refuse the early source and require the magenta ordinary 1080p
copy to air at the same boundary. Both copies are sent in the same fixed 4K
output for this test. In the synthetic clock the cut is at four seconds of
media. The actual schedule has 96 seconds between programmes.

```sh
python3 -B scripts/channel-quality-proof/fixture.py generate "$fixture_dir" --suite uhd --seconds 24
ETHER_CHANNEL_UHD_FIXTURES="$fixture_dir" go test ./internal/livetv \
  -run 'TestChannelQualityRealUHDProgrammeAtFixedHeight|TestChannelUHDUsesBitstreamTransferWithoutContainerTag' -count=1 -v
```

The synthetic handoff uses SDR and a software H.264 encoder. Run the exact
normal integrated build with its measured fixed 4K HEVC path separately. For
the HDR run, establish the source transfer and base layer from the probe,
compare the SMPTE 2084 and HLG samples to a known SDR conversion, and capture
the decoded client picture. Pair a 4K-capable client and one capped at 1080p.
Verify the stream caps, peak physical processes and first-tune times on the
same hardware as beta 9. A title with only a 4K release cannot take the ordinary
cold source path. When no ready ordinary substitute exists, record the existing
channel fallback at the start, then the real source at the next prepared airing.
