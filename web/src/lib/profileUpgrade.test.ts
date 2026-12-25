import { describe, expect, it } from "vitest";
import { upgradeTarget, withUpgrade } from "./profileUpgrade";
import type { QualityItem, QualityProfile } from "./types";

const row = (...qualities: string[]): QualityItem => ({ qualities });
const profile = (
  qualityOrder: QualityItem[],
  untilQuality?: string,
  maxHeight = 2160,
): QualityProfile => ({
  name: "HD",
  maxHeight,
  minHeight: 0,
  allowHdr: true,
  allowDolbyVision: true,
  minSizeMbPerMin: 0,
  maxSizeMbPerMin: 0,
  preferredLanguages: null,
  allowCam: false,
  qualityOrder,
  upgrade: untilQuality === undefined ? undefined : { untilQuality },
});
const web = "webdl-1080";
const disc = "bluray-1080";

describe("the quality at which upgrades stop", () => {
  it.each<[string, QualityProfile, string, string | null, string[]]>([
    ["absent is the best", profile([row(disc), row(web)]), "", null, ["", disc, web]],
    ["in the list", profile([row(disc), row(web)], web), web, null, ["", disc, web]],
    ["its row removed", profile([row(disc)], web), web, "unknown", ["", disc, web]],
    ["its row merged", profile([row(disc, web)], web), web, null, ["", web]],
    ["its row split", profile([row(disc), row(web)], disc), disc, null, ["", disc, web]],
    [
      "not one of Ether's",
      profile([row(disc)], "Raw-HD"),
      "Raw-HD",
      "unknown",
      ["", disc, "Raw-HD"],
    ],
    [
      "over the maximum",
      profile([row("webdl-2160"), row(web)], "webdl-2160", 1080),
      "webdl-2160",
      "unknown",
      ["", web, "webdl-2160"],
    ],
    [
      "a row partly over it",
      profile([row("webdl-2160", web)], undefined, 1080),
      "",
      null,
      ["", web],
    ],
    ["everything over it", profile([row("webdl-2160")], undefined, 1080), "", "none", [""]],
    ["without a list", profile([]), "", null, [""]],
    ["named without a list", profile([], web), web, "unknown", ["", web]],
    ["no maximum", profile([row("webdl-2160")], undefined, 0), "", null, ["", "webdl-2160"]],
  ])("%s", (_name, p, value, problem, options) => {
    const target = upgradeTarget(p);
    expect(target).toMatchObject({ value, problem });
    expect(target.options.map((o) => o.value)).toEqual(options);
  });

  it("names a quality that Ether does not know as it came", () => {
    expect(upgradeTarget(profile([], "unknown:Raw-HD")).options.at(-1)?.label).toBe("Raw-HD");
  });
});

it("changes one setting, and an absent one is left out", () => {
  const p = profile([], web);
  expect(withUpgrade(p, "untilScore", 0).upgrade).toEqual({ untilQuality: web, untilScore: 0 });
  expect(withUpgrade(p, "allowed", false).upgrade).toEqual({ untilQuality: web, allowed: false });
  expect(withUpgrade(p, "untilQuality", undefined).upgrade).toBeUndefined();
});
