import { describe, expect, it } from "vitest";
import table from "../test/fixtures/source-cases.json";
import {
  maySearch,
  nobodyLeft,
  sourceRows,
  sourcesIncomplete,
  type SourceRow,
} from "./releaseSources";
import type { Indexer, PluginIndexerRow, ReleaseSources } from "./types";

const rows = Object.entries(table.rows).map(([name, row]): SourceRow => ({
  enabled: true,
  onlyChosen: false,
  nzbs: false,
  name,
  ...(row as { id: string; kind: SourceRow["kind"] }),
}));

describe("who may be asked", () => {
  // The server is tested on the same table (internal/releasepolicy/sources_test.go).
  it.each(table.cases)("$name", ({ limits, asked }) => {
    const got = rows
      .filter((row) => maySearch(row, ...(limits as (ReleaseSources | null)[])))
      .map(({ name }) => name);
    expect(got).toEqual(asked);
  });
});

describe("why nobody is left to ask", () => {
  const [usenet, torrent, special, addon, nzbs] = rows as [
    SourceRow,
    SourceRow,
    SourceRow,
    SourceRow,
    SourceRow,
  ];
  const noUsenet = "No Usenet indexer is set up. Add-ons are asked only if you choose them here.";
  it.each<[string, SourceRow[], ReleaseSources | undefined, string | null]>([
    ["an add-on that declares NZBs is asked", [nzbs], { from: "usenet" }, null],
    ["an add-on that does not is not", [torrent, addon], { from: "usenet" }, noUsenet],
    ["one that is named is", [addon], { from: "usenet", indexers: ["plugin:a"] }, null],
    ["nobody is there", [], { from: "usenet" }, noUsenet],
    ["the only one is switched off", [{ ...usenet, enabled: false }], { from: "usenet" }, noUsenet],
    ["no torrents", [usenet], { from: "debrid" }, "No torrent indexer or add-on is set up."],
    [
      "the chosen one is gone",
      [usenet],
      { indexers: ["gone"] },
      "The chosen indexers are not there any more, so nothing is found.",
    ],
    [
      "the chosen one has the other kind",
      [usenet, torrent],
      { from: "usenet", indexers: ["tor"] },
      "None of the chosen indexers can be asked here, so nothing is found.",
    ],
    [
      "all serve only where they are chosen",
      [special],
      undefined,
      "Every indexer is used only where it is chosen. Choose them here.",
    ],
    ["nothing is set up and nothing chosen", [], undefined, null],
    ["none is chosen yet", [usenet], { indexers: [] }, null],
  ])("%s", (_, among, own, why) => {
    expect(nobodyLeft(among, own)).toBe(why);
  });

  it("cannot save a choice of none", () => {
    expect(sourcesIncomplete({ indexers: [] })).toBe(true);
    expect(sourcesIncomplete({ from: "usenet" })).toBe(false);
    expect(sourcesIncomplete(undefined)).toBe(false);
  });
});

it("reads the settings and the plugins", () => {
  const indexers = [
    { id: "a", name: "A", enabled: true },
    { id: "b", name: "", enabled: false, kind: "zilean", onlyWhereChosen: true },
    { id: "c", name: "C", enabled: true, kind: "stremio", protocol: "torrent" },
  ] as Indexer[];
  const plugins = [
    { id: "plugin:u", name: "U", enabled: true, class: "usenet" },
  ] as PluginIndexerRow[];
  expect(sourceRows(indexers, plugins)).toEqual([
    { id: "a", name: "A", kind: "usenet", enabled: true, onlyChosen: false, nzbs: false },
    { id: "b", name: "b", kind: "torrent", enabled: false, onlyChosen: true, nzbs: false },
    { id: "c", name: "C", kind: "addon", enabled: true, onlyChosen: false, nzbs: false },
    { id: "plugin:u", name: "U", kind: "addon", enabled: true, onlyChosen: false, nzbs: true },
  ]);
});
