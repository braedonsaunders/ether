import { describe, expect, it } from "vitest";
import { exportEtherPreset, importEtherPreset } from "./presetTransfer";

describe("Ether preset transfer", () => {
  it("round trips style data while excluding unrelated settings", () => {
    const source = {
      quality: true,
      ribbonText: "NEW",
      canvas: { elements: [{ id: "x", kind: "text" as const, text: "hello", onClick: "bad" }] },
    };
    const result = importEtherPreset(exportEtherPreset("My style", source));
    expect(result.name).toBe("My style");
    expect(result.override.quality).toBe(true);
    expect(result.override.canvas?.elements?.[0]).not.toHaveProperty("onClick");
  });
  it.each([{ ratings: "false" }, { style: "unknown" }, { quality: [] }, { token: "secret" }])(
    "rejects invalid styles %o",
    (override) => {
      expect(() =>
        importEtherPreset(JSON.stringify({ format: "ether-poster-preset", version: 1, override })),
      ).toThrow();
    },
  );
  it("rejects malformed, unsupported, and oversized files", () => {
    expect(() => importEtherPreset("{}")).toThrow();
    expect(() =>
      importEtherPreset(
        JSON.stringify({ format: "ether-poster-preset", version: 99, override: {} }),
      ),
    ).toThrow();
    expect(() => importEtherPreset("x".repeat(1_000_001))).toThrow();
  });
});
