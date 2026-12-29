import { expect, it } from "vitest";
import { guideSourceStatus } from "./GuideData";
import type { Source } from "./model";

it("says nothing of a guide that the server has not counted yet", () => {
  const source = { id: "s", name: "Guide", kind: "xmltv" } as unknown as Source;
  expect(guideSourceStatus(source, 0, 0).text).toBe("—");
  expect(guideSourceStatus({ ...source, guideChannelCount: 12 }, 0, 0).text).toBe("12 channels");
});
