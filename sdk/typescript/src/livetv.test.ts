import test from "node:test";
import assert from "node:assert/strict";
import { createMockHostClient } from "./testing.ts";

test("mock livetv.channels hides excluded channels unless includeExcluded is true", async () => {
  const host = createMockHostClient({
    livetvSources: [
      {
        id: "src-1",
        name: "Infinity",
        kind: "xtream",
        channelCount: 2,
        groups: [
          { name: "Sports", channels: 1 },
          { name: "PPV Events", channels: 1, excluded: true },
        ],
      },
    ],
    livetvChannels: new Map([
      [
        "src-1",
        [
          {
            id: "ch-1",
            sourceId: "src-1",
            name: "ESPN",
            group: "Sports",
            enabled: true,
            streamRef: "livetv-ref://src-1/ch:ch-1",
          },
          {
            id: "xt:100",
            sourceId: "src-1",
            name: "UFC Main",
            group: "PPV Events",
            enabled: true,
            excluded: true,
            streamRef: "livetv-ref://src-1/xt:100",
          },
        ],
      ],
    ]),
  });

  const defaultPage = await host.livetv!.channels("src-1");
  assert.deepEqual(
    defaultPage.channels.map((c) => c.id),
    ["ch-1"],
  );

  const exclPage = await host.livetv!.channels("src-1", { includeExcluded: true });
  assert.deepEqual(
    exclPage.channels.map((c) => c.id),
    ["ch-1", "xt:100"],
  );
});
