import type { CanvasDesign, CanvasElement, ObjectPlacement, StyleOverride } from "../model";

export type ImportCandidate = {
  name: string;
  override: StyleOverride;
  report: { name: string; status: "supported" | "partial" | "skipped"; detail: string }[];
};

const flags = [
  "enabled",
  "status",
  "quality",
  "ratings",
  "details",
  "episodeBadges",
  "landscape",
  "ageRating",
  "hideDenominator",
  "hideDot",
] as const;
const choices = {
  ageRatingFormat: ["badge", "text"],
  style: ["glass", "solid", "minimal"],
  position: ["bottom", "top"],
  size: ["small", "medium", "large", "extra-large"],
  ratingStyle: ["combined", "sources"],
  artworkMode: ["", "original", "textless"],
  logoSize: ["", "small", "medium", "large"],
  vignette: ["", "none", "dark", "tinted"],
  ratingSourceFormat: ["icon", "text"],
  ratingLayout: ["", "pills", "frosted_bar", "score_bar", "minimalist", "clean", "off"],
  ratingPalette: ["", "tiered", "poster", "accent"],
  ribbonShape: ["", "pill", "notch", "sash", "banner", "top_strip", "bottom_strip", "off"],
  ribbonFinish: ["", "frosted", "filled"],
  ribbonTrigger: [
    "",
    "automatic",
    "new",
    "leaving",
    "top_rated",
    "quality",
    "collection",
    "custom",
    "status",
  ],
  ribbonContent: ["", "text", "network", "network_and_label"],
  qualityStyle: [
    "",
    "pills",
    "bookmark",
    "edge_pill",
    "quality_age",
    "icon_row",
    "age_only",
    "off",
  ],
  ageStyle: ["", "shield", "pill", "minimal"],
} satisfies Partial<{ [K in keyof StyleOverride]: StyleOverride[K][] }>;
const text = (v: unknown, max = 500) => typeof v === "string" && v.length <= max;
function canvas(value: unknown): CanvasDesign | undefined {
  if (!value || typeof value !== "object" || Array.isArray(value)) return;
  const v = value as Record<string, unknown>,
    out: CanvasDesign = {};
  if (v.creditsIcon === "film" || v.creditsIcon === "star" || v.creditsIcon === "text")
    out.creditsIcon = v.creditsIcon;
  if (
    v.creditsBackdrop === "" ||
    v.creditsBackdrop === "none" ||
    v.creditsBackdrop === "filled" ||
    v.creditsBackdrop === "frosted"
  )
    out.creditsBackdrop = v.creditsBackdrop;
  if (typeof v.creditsLocal === "boolean") out.creditsLocal = v.creditsLocal;
  if (text(v.text, 2000)) out.text = v.text as string;
  if (text(v.shape, 100)) out.shape = v.shape as string;
  if (
    v.networkColor === "original" ||
    v.networkColor === "white" ||
    v.networkColor === "black" ||
    v.networkColor === "auto"
  )
    out.networkColor = v.networkColor;
  if (
    typeof v.networkBackdrop === "string" &&
    ["", "none", "frosted", "filled"].includes(v.networkBackdrop)
  )
    out.networkBackdrop = v.networkBackdrop as CanvasDesign["networkBackdrop"];
  if (Array.isArray(v.order))
    out.order = v.order.filter((x): x is string => text(x, 100)).slice(0, 100);
  if (Array.isArray(v.elements) && v.elements.length > 12)
    throw new Error("A design can contain up to 12 custom layers.");
  if (Array.isArray(v.elements))
    out.elements = v.elements.slice(0, 100).flatMap((item): CanvasElement[] => {
      if (!item || typeof item !== "object" || Array.isArray(item)) return [];
      const e = item as Record<string, unknown>;
      if (!text(e.id, 64) || !e.id || (e.kind !== "text" && e.kind !== "shape")) return [];
      const clean: CanvasElement = { id: e.id as string, kind: e.kind as CanvasElement["kind"] };
      for (const k of ["name", "text", "color", "strokeColor"] as const)
        if (text(e[k], 2000)) clean[k] = e[k] as string;
      for (const k of [
        "fontSize",
        "strokeWidth",
        "width",
        "height",
        "x",
        "y",
        "scale",
        "opacity",
      ] as const)
        if (typeof e[k] === "number" && Number.isFinite(e[k])) clean[k] = e[k];
      if (typeof e.align === "string" && ["left", "center", "right"].includes(e.align))
        clean.align = e.align as CanvasElement["align"];
      if (
        typeof e.shape === "string" &&
        ["rectangle", "rounded", "ellipse", "frame", "line"].includes(e.shape)
      )
        clean.shape = e.shape as CanvasElement["shape"];
      if (
        typeof e.textBackdrop === "string" &&
        ["", "none", "frosted", "filled"].includes(e.textBackdrop)
      )
        clean.textBackdrop = e.textBackdrop as CanvasElement["textBackdrop"];
      for (const k of ["hidden", "locked"] as const) if (typeof e[k] === "boolean") clean[k] = e[k];
      return [clean];
    });
  if (v.objects && typeof v.objects === "object" && !Array.isArray(v.objects)) {
    const objects: Record<string, ObjectPlacement> = {};
    for (const [key, raw] of Object.entries(v.objects as Record<string, unknown>).slice(0, 100))
      if (
        [
          "vignette",
          "logo",
          "network",
          "credits",
          "ribbon",
          "marks",
          "age",
          "ratings",
          "text",
          "shape",
        ].includes(key) &&
        raw &&
        typeof raw === "object" &&
        !Array.isArray(raw)
      ) {
        const placement = raw as Record<string, unknown>,
          clean: ObjectPlacement = {};
        for (const k of ["x", "y", "scale", "opacity"] as const)
          if (typeof placement[k] === "number" && Number.isFinite(placement[k]))
            clean[k] = placement[k];
        for (const k of ["hidden", "locked"] as const)
          if (typeof placement[k] === "boolean") clean[k] = placement[k];
        objects[key] = clean;
      }
    out.objects = objects;
  }
  return out;
}

export function exportEtherPreset(name: string, override: StyleOverride): string {
  const clean = sanitize(override);
  return JSON.stringify(
    { format: "ether-poster-preset", version: 1, name: name.slice(0, 100), override: clean },
    null,
    2,
  );
}

function sanitize(value: unknown): StyleOverride {
  if (!value || typeof value !== "object" || Array.isArray(value))
    throw new Error("Preset override must be an object");
  const input = value as Record<string, unknown>,
    out: Record<string, unknown> = {};
  for (const key of flags) {
    if (input[key] === undefined) continue;
    if (typeof input[key] !== "boolean") throw new Error("Invalid preset flag: " + key);
    out[key] = input[key];
  }
  for (const [key, allowed] of Object.entries(choices)) {
    const setting = input[key];
    if (setting === undefined) continue;
    if (typeof setting !== "string" || !(allowed as string[]).includes(setting))
      throw new Error("Invalid preset setting: " + key);
    out[key] = setting;
  }
  for (const key of ["accent", "ribbonText", "ribbonColor"]) {
    if (input[key] === undefined) continue;
    if (!text(input[key])) throw new Error("Invalid preset text: " + key);
    out[key] = input[key];
  }
  const sources = input.ratingSources;
  if (sources !== undefined) {
    if (sources !== null && (!Array.isArray(sources) || !sources.every((x) => text(x, 128))))
      throw new Error("Invalid rating providers");
    out.ratingSources = sources;
  }
  if (input.canvas !== undefined) {
    const design = canvas(input.canvas);
    if (!design || (!Object.keys(design).length && !Object.keys(out).length))
      throw new Error("Invalid preset canvas");
    out.canvas = design;
  }
  if (!Object.keys(out).length) throw new Error("No poster style settings found");
  return out as StyleOverride;
}

export function importEtherPreset(source: string): ImportCandidate {
  if (source.length > 1_000_000) throw new Error("Preset file is too large");
  let parsed: unknown;
  try {
    parsed = JSON.parse(source);
  } catch {
    throw new Error("Invalid preset JSON");
  }
  if (!parsed || typeof parsed !== "object" || Array.isArray(parsed))
    throw new Error("Invalid Ether preset");
  const doc = parsed as Record<string, unknown>;
  if (doc.format !== "ether-poster-preset" || doc.version !== 1)
    throw new Error("Unsupported Ether preset format or version");
  if (!doc.override || typeof doc.override !== "object" || Array.isArray(doc.override))
    throw new Error("Preset override is missing");
  return {
    name: text(doc.name, 100) ? (doc.name as string) : "Imported preset",
    override: sanitize(doc.override),
    report: [
      { name: "Ether preset", status: "supported", detail: "Portable style settings imported." },
    ],
  };
}
