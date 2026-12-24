import { describe, expect, it } from "vitest";
import type { AdminsSession } from "./admins";
import { choiceBody, keptListAccess, KEEP_EVERYTHING } from "./keptLists";

const admin = (permissions: string[], fullAccess = false): AdminsSession => ({
  id: 7,
  name: "Sam",
  role: { id: 1, name: "Helper", permissions, fullAccess, members: 1 },
});

describe("who may see and change a kept list", () => {
  const sources = ["sources.manage", "library.view"];
  it.each([
    ["the owner", null, "watchlist:2", true, true],
    ["full access", admin([], true), "watchlist:2", true, true],
    ["nobody without Sources", admin(["viewers.manage"]), "collection:42", false, false],
    ["Sources view", admin(["sources.view"]), "collection:42", true, false],
    ["Sources manage", admin(["sources.manage"]), "collection:42", true, true],
    ["one's own watchlist", admin(["sources.manage"]), "watchlist:7", true, true],
    ["another's without Viewers", admin(sources), "watchlist:2", false, false],
    ["another's to look at", admin([...sources, "viewers.view"]), "watchlist:2", true, false],
    ["another's to change", admin([...sources, "viewers.manage"]), "watchlist:2", true, true],
    [
      "another's without Library",
      admin(["sources.manage", "viewers.manage"]),
      "watchlist:2",
      false,
      false,
    ],
  ] as const)("%s", (_, admins, source, view, manage) => {
    expect(keptListAccess(admins, source)).toEqual({ view, manage });
  });
});

describe("the body of a choice", () => {
  it("has first or now only when they are chosen", () => {
    const { shows } = KEEP_EVERYTHING;
    const body = (over: object) => choiceBody("collection:42", { ...KEEP_EVERYTHING, ...over });
    expect(body({})).toEqual({ source: "collection:42", shows });
    expect(body({ first: 25 })).toEqual({ source: "collection:42", first: 25, shows });
    expect(body({ now: true })).toEqual({ source: "collection:42", now: true, shows });
  });
});
