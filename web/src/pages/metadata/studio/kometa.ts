import { parseDocument } from "yaml";
import type { StyleOverride } from "../model";
import type { ImportCandidate } from "./presetTransfer";

type Mapping = Record<string, unknown>;
function mapping(value: unknown): Mapping | undefined {
  return value && typeof value === "object" && !Array.isArray(value)
    ? (value as Mapping)
    : undefined;
}

function readYaml(source: string): unknown {
  if (source.length > 1_000_000) throw new Error("Kometa configuration is too large.");
  try {
    const doc = parseDocument(source, { stringKeys: true, prettyErrors: false });
    if (doc.errors.length || doc.warnings.length) throw new Error();
    return doc.toJS({ maxAliasCount: 0 });
  } catch {
    // Parser diagnostics may contain a config line with credentials.
    throw new Error("Invalid or unsafe Kometa YAML. Check indentation and remove aliases.");
  }
}

// Kometa names the image separately from the Plex rating slot. This is a
// visual approximation, since the two servers may use different score feeds.
const ratingImages = new Map([
  ["rt_tomato", "tomatoes"],
  ["rt_popcorn", "popcorn"],
  ["imdb", "imdb"],
  ["tmdb", "tmdb"],
  ["metacritic", "metacritic"],
  ["trakt", "trakt"],
  ["letterboxd", "letterboxd"],
]);

function addDefault(style: StyleOverride, key: string, vars?: Mapping): string | undefined {
  switch (key) {
    case "mediastinger":
      ((style.canvas ??= {}).objects ??= {}).credits = {};
      return "Credits scene badge for movies with mid- or post-credits TMDB keywords.";
    case "resolution":
    case "audio_codec":
    case "video_format":
      style.quality = true;
      style.qualityStyle = "pills";
      return "Ether groups resolution, HDR and available audio badges in one quality layer.";
    case "ratings": {
      style.ratings = true;
      style.ratingStyle = "sources";
      style.ratingLayout = "pills";
      const providers = new Set<string>();
      for (const slot of [1, 2, 3]) {
        const image = vars?.[`rating${slot}_image`];
        const provider = typeof image === "string" && ratingImages.get(image.toLowerCase());
        if (provider) providers.add(provider);
      }
      if (providers.size) {
        style.ratingSources = [...providers];
        style.ratingSourceFormat = "icon";
        if ([1, 2, 3].some((i) => vars?.[`rating${i}_vertical_align`] === "bottom"))
          style.position = "bottom";
        return (
          "Matched rating icons to Ether sources (" +
          style.ratingSources.join(", ") +
          "). Scores depend on enabled providers. Individual offsets and styling are omitted."
        );
      }
      return "Uses the rating providers configured in Ether. Custom variables are omitted.";
    }
    case "ribbon":
      style.status = true;
      style.ribbonShape = "sash";
      style.ribbonTrigger = "automatic";
      return "Uses Ether’s automatic ribbon rules.";
    case "streaming":
    case "network":
      ((style.canvas ??= {}).objects ??= {}).network = {};
      return "Uses the title’s network logo when available. Regional streaming availability is not evaluated.";
    case "commonsense":
    case "content_rating_us_movie":
    case "content_rating_us_show":
    case "content_rating_uk":
    case "content_rating_au":
    case "content_rating_de":
    case "content_rating_nz":
      style.ageRating = true;
      style.ageRatingFormat = "badge";
      ((style.canvas ??= {}).objects ??= {}).age = {};
      if (key === "commonsense")
        return "Uses Ether’s age certification badge. Common Sense Media age recommendations are unavailable.";
      return "Uses the age rating from Ether’s metadata, which may differ by region.";
  }
}

function addText(style: StyleOverride, definition: unknown): boolean {
  const item = mapping(definition);
  // Allow only overlays that apply to all items. Ignoring a builder could show
  // a badge on titles that the original design intentionally excluded.
  if (
    !item ||
    Object.keys(item).some((k) => !["overlay", "plex_all"].includes(k)) ||
    ("plex_all" in item && item.plex_all !== true)
  )
    return false;
  const overlay = mapping(item.overlay);
  const name = overlay?.name ?? item.overlay;
  if (
    overlay &&
    Object.keys(overlay).some(
      (k) =>
        ![
          "name",
          "horizontal_align",
          "vertical_align",
          "horizontal_offset",
          "vertical_offset",
          "font",
          "font_size",
          "font_color",
          "back_color",
          "back_radius",
          "back_padding",
        ].includes(k),
    )
  )
    return false;
  const text = typeof name === "string" ? /^text\((.+)\)$/i.exec(name)?.[1]?.trim() : undefined;
  if (!text || text.length > 80 || /<<|>>|\{\{|\}\}|\$\{|\[\[|\]\]/.test(text)) return false;
  const elements = ((style.canvas ??= {}).elements ??= []);
  if (elements.length >= 12) return false;
  const color = overlay?.font_color;
  const y =
    overlay?.vertical_align === "top" ? 0.05 : overlay?.vertical_align === "bottom" ? 0.85 : 0.44;
  elements.push({
    id: "kometa-text-" + elements.length,
    kind: "text",
    text,
    align: "center",
    x: 0.2,
    y,
    scale: 1,
    opacity: 1,
    fontSize: 1,
    color: typeof color === "string" && /^#[0-9a-f]{6}$/i.test(color) ? color : "#ffffff",
  });
  return true;
}

export function importKometa(
  source: string,
  files: Record<string, string> = {},
): ImportCandidate[] {
  const parsed = readYaml(source);
  const root = Array.isArray(parsed) ? { overlay_files: parsed } : mapping(parsed);
  if (!root) throw new Error("Expected Kometa libraries, overlay_files or overlays.");
  const libraries = mapping(root.libraries);
  const groups = libraries ? Object.entries(libraries) : [["Kometa", root] as const];
  const results: ImportCandidate[] = [];
  const cache = new Map<string, Mapping | undefined>();
  let count = 0;
  for (const [library, raw] of groups) {
    const lib = mapping(raw);
    if (!lib) continue;
    const report: ImportCandidate["report"] = [];
    const style: StyleOverride = {
      quality: false,
      ratings: false,
      details: false,
      status: false,
      ageRating: false,
      landscape: false,
    };
    function add(
      name: string,
      status: ImportCandidate["report"][number]["status"],
      detail: string,
    ) {
      if (++count > 1000)
        throw new Error("Choose fewer libraries or overlays (maximum 1,000 entries).");
      report.push({ name: name.slice(0, 100), status, detail });
    }
    function custom(overlays: Mapping) {
      for (const [label, definition] of Object.entries(overlays)) {
        if (addText(style, definition))
          add(label, "partial", "Static text imported. Check placement and styling in the editor.");
        else
          add(
            label,
            "skipped",
            "Only unconditional static text is supported, up to 12 layers of 80 characters each.",
          );
      }
    }
    const entries = lib.overlay_files;
    for (const value of Array.isArray(entries) ? entries : entries == null ? [] : [entries]) {
      const entry = typeof value === "string" ? { file: value } : mapping(value);
      const key = entry?.default ?? entry?.pmm;
      const path = entry?.file;
      const vars = mapping(entry?.template_variables);
      if (
        !entry ||
        Object.keys(entry).some(
          (k) => !["default", "pmm", "file", "template_variables"].includes(k),
        ) ||
        (vars &&
          Object.keys(vars).some((k) =>
            /^(builder_level|limit|exclude|include|use_|suppress|condition|filter|schedule)/i.test(
              k,
            ),
          )) ||
        (entry.template_variables !== undefined && !vars)
      ) {
        add(
          typeof key === "string" ? key : "Overlay",
          "skipped",
          "Unsupported source, scope or condition.",
        );
      } else if (typeof key === "string") {
        const detail = addDefault(style, key, vars);
        if (key === "mediastinger" && !vars && detail) add(key, "supported", detail);
        else if (!detail) add(key, "skipped", "No native equivalent for this Kometa default.");
        else
          add(
            key,
            "partial",
            detail + (vars && key !== "ratings" ? " Template variables were not applied." : ""),
          );
      } else if (typeof path === "string" && !vars) {
        const file = path.split(/[\\/]/).pop() ?? "";
        if (!Object.hasOwn(files, file)) {
          add(file, "skipped", "Referenced YAML file was not uploaded.");
          continue;
        }
        if (!cache.has(file)) {
          try {
            cache.set(file, mapping(mapping(readYaml(files[file]!))?.overlays));
          } catch {
            cache.set(file, undefined);
          }
        }
        const overlays = cache.get(file);
        if (overlays && Object.keys(overlays).length) {
          const start = report.length;
          custom(overlays);
          const rows = report.slice(start);
          if (rows.length > 1 && rows.every((row) => row.status === "skipped")) {
            report.length = start;
            add(
              file,
              "skipped",
              rows.length +
                " overlays need unsupported builders, images or styling. No rules were applied.",
            );
          }
        } else add(file, "skipped", "Invalid or missing overlay definitions.");
      } else add("Overlay", "skipped", "Unsupported file reference or template.");
    }
    const overlays = mapping(lib.overlays);
    if (overlays) custom(overlays);
    if (report.length)
      results.push({
        name: library.slice(0, 100),
        override: report.every((r) => r.status === "skipped") ? {} : style,
        report,
      });
  }
  return results;
}
