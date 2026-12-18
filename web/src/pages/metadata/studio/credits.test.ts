import { describe, expect, it } from "vitest";
import { applyPresetById, normalizeOverlays, snapshotAsStyleOverride } from "../model";
import {
  addPosterElement,
  removePosterElement,
  updateObjectPlacement,
  listPosterLayers,
} from "./elements";
import { importKometa } from "./kometa";
import { exportEtherPreset, importEtherPreset } from "./presetTransfer";

describe("Credits scene", () => {
  it("activates the credits layer from a MediaStinger-only config", () => {
    const candidate = importKometa("- default: mediastinger")[0]!;
    expect(candidate.report[0]?.status).toBe("supported");
    const draft = applyPresetById(normalizeOverlays({}), "import", [
      { ...candidate, id: "import", description: "" },
    ]);
    expect(draft.enabled).toBe(true);
    expect(listPosterLayers(draft).map((l) => l.id)).toContain("credits");
    expect(draft.canvas?.creditsLocal).toBeFalsy();
    expect(removePosterElement(draft, "credits").enabled).toBe(false);
  });
  it("preserves local detection, style and placement in a portable preset", () => {
    const { next } = addPosterElement(normalizeOverlays({}), "credits");
    const settings = updateObjectPlacement(next, "credits", { scale: 1.2, x: 0.4, y: 0.1 });
    const canvas = {
      ...settings.canvas,
      creditsIcon: "star" as const,
      creditsBackdrop: "none" as const,
      creditsLocal: true,
    };
    const json = exportEtherPreset("Test", snapshotAsStyleOverride({ ...settings, canvas }));
    expect(importEtherPreset(json).override.canvas).toEqual(canvas);
  });
});
