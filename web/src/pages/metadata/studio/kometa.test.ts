import { describe, expect, it } from "vitest";
import { importKometa } from "./kometa";
import { applyPresetById, normalizeOverlays } from "../model";

describe("Kometa import", () => {
  it("isolates libraries, merges defaults and excludes unrelated config", () => {
    const result = importKometa(`plex:
  token: supersecret
libraries:
  Movies:
    overlay_files:
      - default: resolution
      - default: ratings
        template_variables:
          rating1_image: rt_tomato
          rating2_image: rt_popcorn
      - default: ribbon
      - default: streaming
      - default: audio_codec
  Shows:
    overlay_files:
      - default: content_rating_us_show`);
    expect(JSON.stringify(result)).not.toContain("supersecret");
    expect(result.map((r) => r.name)).toEqual(["Movies", "Shows"]);
    expect(result[0]?.override).toMatchObject({
      quality: true,
      ratings: true,
      status: true,
      canvas: { objects: { network: {} } },
    });
    expect(result[0]?.report).toHaveLength(5);
    expect(result[0]?.override.ratingSources).toEqual(["tomatoes", "popcorn"]);
    const preset = { ...result[1]!, id: "import", description: "" };
    expect(applyPresetById(normalizeOverlays({ quality: true }), "import", [preset])).toMatchObject(
      { enabled: true, quality: false, ageRating: true, ratings: false },
    );
  });

  it("reads list snippets and files by basename without fetching missing references", () => {
    const [result] = importKometa(
      `- file: /config/overlays/local.yml
- file: missing.yml
- default: resolution`,
      {
        "local.yml": `overlays:
  Label:
    overlay:
      name: text(CLASSIC)
      vertical_align: top
    plex_all: true
  Another:
    overlay: text(SECOND)`,
      },
    );
    expect(result?.override.canvas?.elements?.map((e) => e.text)).toEqual(["CLASSIC", "SECOND"]);
    expect(result?.report.map((r) => r.status)).toEqual([
      "partial",
      "partial",
      "skipped",
      "partial",
    ]);
    expect(result?.override.quality).toBe(true);
  });

  it("skips conditional or dynamic layers even with familiar names", () => {
    const [result] = importKometa(`overlay_files:
  - default: resolution
    template_variables:
      builder_level: episode
  - default: unknown
overlays:
  Ratings:
    overlay: text(Movie)
    filters: {year: 1999}
  Label:
    overlay: text(<<title>>)
  Tag:
    overlay: text(Only)
    tmdb_movie: 123`);
    expect(result?.override).toEqual({});
    expect(result?.report).toHaveLength(5);
  });
  it("rejects large documents, malformed YAML and aliases without exposing input", () => {
    expect(() => importKometa("x".repeat(1000001))).toThrow(/too large/);
    expect(() => importKometa("a: &a [*a]")).toThrow(/unsafe/);
    expect(() => importKometa("token: [secret")).toThrow(
      /^Invalid or unsafe Kometa YAML\. Check indentation and remove aliases\.$/,
    );
  });
});
