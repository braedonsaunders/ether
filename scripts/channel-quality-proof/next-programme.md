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

## Focused delivery reproductions

These opt-in checks call the server's real registry, encoder admission and
opening paths. They can run with owned synthetic media while the Lab Verifier
runs the canonical HTTP and native-app tests.

```sh
ETHER_CHANNEL_WARM_JOIN_GATE=1 go test ./internal/livetv \
  -run '^TestChannelQualityCoalescedTuneWaitsForPendingMedia$' -count=1
ETHER_CHANNEL_VOD_GATE=1 ETHER_CHANNEL_NEXT_FIXTURES="$fixture_dir" \
  go test ./internal/livetv -run '^TestChannelQualityRealForcedVODAtCapacity$' -count=1
```

In the coalescing test, a shared rendition publishes at 2.75 seconds. Both
viewers must stay attached through the opening. The forced VOD test starts four
viewers in both arrival orders with the middle two requests concurrent. The
movie requests a 480p video encode at 1000 kbps while three channel slots are
charged. Confirm real media for each request and retain the standalone process
samples from the canonical Vela run.
