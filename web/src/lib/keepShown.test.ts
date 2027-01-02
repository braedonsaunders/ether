import { afterEach, expect, it } from "vitest";
import { eventKindDescriptors } from "../pages/notifications/types";
import type { Descriptor } from "./extend";
import { setKeepShown } from "./keepShown";
import { keptListAccess } from "./keptLists";
import { settingsIndex } from "./settings-index";

afterEach(() => setKeepShown(undefined));

it("shows nothing of Keep while it is switched off", () => {
  const event: Descriptor = {
    kind: "eventKind",
    id: "kept.attention",
    owner: "builtin",
    label: { source: "Kept titles need you" },
  };
  const shown = () => [
    keptListAccess(null, "").view,
    settingsIndex().some(({ key }) => key === "keep-enabled"),
    eventKindDescriptors([event]).length > 0,
  ];
  expect(shown()).toEqual([true, true, true]);
  setKeepShown(false);
  expect(shown()).toEqual([false, false, false]);
});
