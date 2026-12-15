import { localized, t } from "../../i18n";

export type ArtworkMode = "" | "original" | "textless";
export type LogoSize = "" | "small" | "medium" | "large";
export type VignetteMode = "" | "none" | "dark" | "tinted";
export type RatingLayout =
  "" | "pills" | "frosted_bar" | "score_bar" | "minimalist" | "clean" | "off";
export type RatingPalette = "" | "tiered" | "poster" | "accent";
export type RibbonShape =
  "" | "pill" | "notch" | "sash" | "banner" | "top_strip" | "bottom_strip" | "off";
export type RibbonFinish = "" | "frosted" | "filled";
export type QualityStyle =
  "" | "pills" | "bookmark" | "edge_pill" | "quality_age" | "icon_row" | "age_only" | "off";

export type RibbonTrigger =
  "" | "automatic" | "new" | "leaving" | "quality" | "collection" | "custom";

export const POSTER_OBJECTS = [
  "vignette",
  "logo",
  "ribbon",
  "age",
  "marks",
  "ratings",
  "shape",
  "text",
] as const;
export type PosterObject = (typeof POSTER_OBJECTS)[number];
export type ObjectPlacement = {
  x?: number;
  y?: number;
  scale?: number;
  hidden?: boolean;
  locked?: boolean;
};
export type CanvasDesign = {
  objects?: Partial<Record<PosterObject, ObjectPlacement>>;
  order?: PosterObject[];
  text?: string;
  shape?: "" | "rectangle" | "ellipse";
};

export type StyleOverride = {
  canvas?: CanvasDesign;
  ribbonTrigger?: RibbonTrigger;
  ribbonText?: string;
  ribbonColor?: string;
  enabled?: boolean;
  status?: boolean;
  quality?: boolean;
  ratings?: boolean;
  details?: boolean;
  episodeBadges?: boolean;
  landscape?: boolean;
  ageRating?: boolean;
  style?: Overlays["style"];
  position?: Overlays["position"];
  size?: Overlays["size"];
  accent?: string;
  ratingStyle?: Overlays["ratingStyle"];
  artworkMode?: ArtworkMode;
  logoSize?: LogoSize;
  vignette?: VignetteMode;
  ratingLayout?: RatingLayout;
  ratingPalette?: RatingPalette;
  ribbonShape?: RibbonShape;
  ribbonFinish?: RibbonFinish;
  qualityStyle?: QualityStyle;
  hideDenominator?: boolean;
  hideDot?: boolean;
};

export type StyleRule = {
  id: string;
  name?: string;
  library?: string;
  client?: string;
  preset?: string;
  override?: StyleOverride;
};

export type StudioPreset = {
  id: string;
  name: string;
  description: string;
  override: StyleOverride;
};

export type OverlayCacheStats = {
  memoryHits: number;
  diskHits: number;
  renders: number;
  coalesced: number;
  memoryEvictions: number;
  diskEvictions: number;
  diskErrors: number;
  memoryBytes: number;
  diskBytes: number;
  memoryLimitBytes?: number;
  diskLimitBytes?: number;
  memoryEntries: number;
  diskEntries: number;
  inFlight: number;
};

export type Overlays = {
  canvas?: CanvasDesign;
  ribbonTrigger: RibbonTrigger;
  ribbonText: string;
  ribbonColor: string;
  enabled: boolean;
  episodeBadges: boolean;
  status: boolean;
  quality: boolean;
  ratings: boolean;
  ratingStyle: "sources" | "combined";
  details: boolean;
  personalize: boolean;
  localize: boolean;
  style: "glass" | "solid" | "minimal";
  position: "bottom" | "top";
  accent: string;
  size: "small" | "medium" | "large" | "extra-large";
  hideDenominator: boolean;
  hideDot: boolean;
  disabledBadgeSets: string[];
  artworkMode: ArtworkMode;
  logoSize: LogoSize;
  vignette: VignetteMode;
  ratingLayout: RatingLayout;
  ratingPalette: RatingPalette;
  ribbonShape: RibbonShape;
  ribbonFinish: RibbonFinish;
  qualityStyle: QualityStyle;
  landscape: boolean;
  ageRating: boolean;
  rules: StyleRule[];
};

export const normalizeOverlays = (s: Partial<Overlays>): Overlays => {
  const value: Overlays = {
    enabled: false,
    status: false,
    quality: false,
    ratings: false,
    details: false,
    personalize: false,
    localize: false,
    hideDenominator: false,
    hideDot: false,
    landscape: false,
    ...s,
    episodeBadges: s.episodeBadges ?? true,
    ageRating: s.ageRating ?? true,
    ratingStyle: s.ratingStyle === "combined" ? "combined" : "sources",
    style: s.style || "glass",
    position: s.position || "bottom",
    accent: s.accent || "#d4a574",
    size: s.size || "medium",
    disabledBadgeSets: Array.isArray(s.disabledBadgeSets) ? [...s.disabledBadgeSets] : [],
    artworkMode: s.artworkMode ?? "",
    logoSize: s.logoSize ?? "",
    vignette: s.vignette ?? "",
    ratingLayout: s.ratingLayout ?? "",
    ratingPalette: s.ratingPalette ?? "",
    ribbonShape: s.ribbonShape ?? "",
    ribbonFinish: s.ribbonFinish ?? "",
    ribbonTrigger: s.ribbonTrigger ?? "",
    ribbonText: s.ribbonText ?? "",
    ribbonColor: s.ribbonColor ?? "",
    qualityStyle: s.qualityStyle ?? "",
    rules: Array.isArray(s.rules)
      ? s.rules.map((r) => ({
          id: r.id || "",
          name: r.name || "",
          library: r.library || "",
          client: r.client || "",
          preset: r.preset || "",
          override: r.override ? { ...r.override } : {},
        }))
      : [],
  };
  if (value.canvas) {
    value.enabled =
      value.localize ||
      value.personalize ||
      value.landscape ||
      activePosterObjects(value).some((id) => !value.canvas?.objects?.[id]?.hidden);
  }
  return value;
};

export function activePosterObjects(s: Overlays): PosterObject[] {
  return POSTER_OBJECTS.filter((id) => {
    switch (id) {
      case "vignette":
        return s.vignette === "dark" || s.vignette === "tinted";
      case "logo":
        return s.artworkMode === "textless";
      case "ribbon":
        return s.status && s.ribbonShape !== "off";
      case "marks":
        return s.quality && s.qualityStyle !== "off";
      case "ratings":
        return (s.ratings || s.details) && s.ratingLayout !== "off";
      case "age":
        return s.ageRating && !!s.canvas?.objects?.age?.scale;
      case "text":
        return !!s.canvas?.text?.trim();
      case "shape":
        return !!s.canvas?.shape;
    }
  });
}

export function clearPosterDesign(s: Overlays): Overlays {
  return normalizeOverlays({
    ...s,
    status: false,
    ratings: false,
    quality: false,
    details: false,
    artworkMode: "original",
    vignette: "none",
    landscape: false,
    localize: false,
    personalize: false,
    canvas: {},
    rules: [],
  });
}

export const STUDIO_PRESETS: StudioPreset[] = localized(() => [
  {
    id: "frosted_notch",
    name: t("Frosted Bar + Notch"),
    description: t("Clearlogo · frosted bar · top notch"),
    override: {
      enabled: true,
      status: true,
      quality: true,
      ratings: true,
      details: true,
      hideDenominator: true,
      artworkMode: "textless",
      logoSize: "medium",
      vignette: "tinted",
      ratingStyle: "combined",
      ratingLayout: "frosted_bar",
      ratingPalette: "tiered",
      ribbonShape: "notch",
      ribbonFinish: "frosted",
      qualityStyle: "bookmark",
    },
  },
  {
    id: "tinted_sash",
    name: t("Tinted Mini + Sash"),
    description: t("Tinted scrim · mini score · sash"),
    override: {
      enabled: true,
      status: true,
      quality: true,
      ratings: true,
      details: true,
      hideDenominator: true,
      artworkMode: "textless",
      logoSize: "medium",
      vignette: "tinted",
      ratingStyle: "combined",
      ratingLayout: "minimalist",
      ratingPalette: "tiered",
      ribbonShape: "sash",
      ribbonFinish: "filled",
      qualityStyle: "edge_pill",
    },
  },
  {
    id: "scorebar_notch",
    name: t("Score Bar + Notch"),
    description: t("Tiered score bar · top notch"),
    override: {
      enabled: true,
      status: true,
      quality: true,
      ratings: true,
      details: true,
      hideDenominator: true,
      artworkMode: "textless",
      logoSize: "medium",
      vignette: "dark",
      ratingStyle: "combined",
      ratingLayout: "score_bar",
      ratingPalette: "tiered",
      ribbonShape: "notch",
      ribbonFinish: "filled",
      qualityStyle: "quality_age",
    },
  },
  {
    id: "clean_sash",
    name: t("Clean Text + Sash"),
    description: t("Crisp score · frosted sash · pill"),
    override: {
      enabled: true,
      status: true,
      quality: true,
      ratings: true,
      details: true,
      hideDenominator: true,
      artworkMode: "textless",
      logoSize: "medium",
      vignette: "dark",
      ratingStyle: "combined",
      ratingLayout: "clean",
      ratingPalette: "tiered",
      ribbonShape: "sash",
      ribbonFinish: "frosted",
      qualityStyle: "edge_pill",
    },
  },
  {
    id: "original_min",
    name: t("Original Art Minimal"),
    description: t("Keeps original poster title intact"),
    override: {
      enabled: true,
      status: true,
      quality: true,
      ratings: true,
      details: false,
      hideDenominator: true,
      artworkMode: "original",
      vignette: "none",
      ratingStyle: "combined",
      ratingLayout: "minimalist",
      ratingPalette: "tiered",
      ribbonShape: "notch",
      ribbonFinish: "frosted",
      qualityStyle: "bookmark",
    },
  },
  {
    id: "cinema_glass",
    name: t("Cinema Glass"),
    description: t("Translucent pills · single row"),
    override: {
      enabled: true,
      status: true,
      quality: true,
      ratings: true,
      details: false,
      hideDenominator: true,
      style: "glass",
      position: "bottom",
      ratingStyle: "sources",
      artworkMode: "original",
      vignette: "dark",
      ratingLayout: "pills",
      ratingPalette: "accent",
      ribbonShape: "pill",
      ribbonFinish: "frosted",
      qualityStyle: "edge_pill",
    },
  },
  {
    id: "spotlight_solid",
    name: t("Spotlight Solid"),
    description: t("High-contrast pills · single row"),
    override: {
      enabled: true,
      status: true,
      quality: true,
      ratings: true,
      details: false,
      hideDenominator: true,
      style: "solid",
      position: "bottom",
      size: "large",
      ratingStyle: "sources",
      artworkMode: "original",
      vignette: "dark",
      ratingLayout: "pills",
      ratingPalette: "accent",
      ribbonShape: "pill",
      ribbonFinish: "filled",
      qualityStyle: "edge_pill",
    },
  },
  {
    id: "clean_posters",
    name: t("Clean Posters"),
    description: t("No overlays · keeps pinned art"),
    override: {
      enabled: true,
      status: false,
      quality: false,
      ratings: false,
      details: false,
      artworkMode: "original",
      vignette: "none",
      ratingLayout: "off",
      ribbonShape: "off",
      qualityStyle: "off",
    },
  },
]);

export const CLIENT_OPTIONS = localized(() => [
  { value: "", label: t("All clients") },
  { value: "plex", label: "Plex" },
  { value: "mediabrowser", label: "Jellyfin / Emby" },
  { value: "vela", label: "Vela" },
  { value: "silo", label: "Silo" },
  { value: "stremio", label: "Stremio" },
]);

export function clientLabel(client: string | undefined): string {
  if (!client) return t("All clients");
  return CLIENT_OPTIONS.find((c) => c.value === client.toLowerCase())?.label ?? client;
}

export function applyStyleOverride(base: Overlays, ov: StyleOverride | undefined): Overlays {
  if (!ov) return base;
  const next: Overlays = { ...base };
  for (const [k, v] of Object.entries(ov)) {
    if (v !== undefined && v !== "") {
      (next as Record<string, unknown>)[k] = v;
    }
  }
  return normalizeOverlays(next);
}

export function applyPresetById(
  base: Overlays,
  presetId: string,
  presets: readonly StudioPreset[] = STUDIO_PRESETS,
): Overlays {
  const found = presets.find((p) => p.id === presetId);
  if (!found) return base;
  return applyStyleOverride(base, found.override);
}

export function detectPresetId(
  settings: Overlays,
  presets: readonly StudioPreset[] = STUDIO_PRESETS,
): string {
  for (const p of presets) {
    const matches = Object.entries(p.override).every(
      ([k, v]) => v === undefined || settings[k as keyof Overlays] === v,
    );
    if (matches) return p.id;
  }
  return "";
}

export function resolveRuleSettings(
  base: Overlays,
  library: string,
  client: string,
  presets: readonly StudioPreset[] = STUDIO_PRESETS,
): Overlays {
  const lib = library.trim();
  const cli = client.trim().toLowerCase();
  if (!base.rules.length || (!lib && !cli)) return base;
  let bestRank = 0;
  let best: StyleRule | undefined;
  for (const r of base.rules) {
    const rLib = (r.library ?? "").trim();
    const rCli = (r.client ?? "").trim().toLowerCase();
    if (!rLib && !rCli) continue;
    if (rLib && rLib.toLowerCase() !== lib.toLowerCase()) continue;
    if (rCli && rCli !== cli) continue;
    const rank = rLib && rCli ? 3 : rLib ? 2 : 1;
    if (rank > bestRank) {
      bestRank = rank;
      best = r;
    }
  }
  if (!best) return base;
  let resolved: Overlays = { ...base, rules: [] };
  if (best.preset) {
    resolved = applyPresetById(resolved, best.preset, presets);
  }
  return applyStyleOverride(resolved, best.override);
}

export function formatCacheBytes(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes <= 0) return "0 B";
  const units = ["B", "KB", "MB", "GB"];
  let value = bytes;
  let idx = 0;
  while (value >= 1024 && idx < units.length - 1) {
    value /= 1024;
    idx++;
  }
  return idx === 0 ? `${Math.round(value)} ${units[idx]}` : `${value.toFixed(1)} ${units[idx]}`;
}

export function previewURL(
  settings: Overlays,
  key: string,
  user?: number | null,
  lang = "en",
  nonce = 0,
  opts?: { aspect?: "portrait" | "landscape"; library?: string; client?: string },
) {
  const params = new URLSearchParams({
    settings: JSON.stringify(settings),
    lang,
    v: String(nonce),
  });
  if (user != null) params.set("userId", String(user));
  if (opts?.aspect === "landscape") params.set("aspect", "landscape");
  if (opts?.library) params.set("library", opts.library);
  if (opts?.client) params.set("client", opts.client);
  return `/ether/api/discovery/overlays/preview/${encodeURIComponent(key)}?${params}`;
}

export type ArtworkExplanation = {
  labels: string[];
  episodeBadgesOff?: boolean;
  layers: {
    key: "status" | "quality" | "ratings" | "details" | (string & {});
    state: "ready" | "unavailable" | "off" | "overflow";
    overflow?: string[];
    labels: string[];
    reason: string;
  }[];
};

export function explanationURL(
  settings: Overlays,
  key: string,
  user: number | null,
  lang: string,
  nonce: number,
  opts?: { library?: string; client?: string },
) {
  return previewURL(settings, key, user, lang, nonce, opts)
    .replace("/ether/api", "")
    .replace("/preview/", "/explain/");
}
