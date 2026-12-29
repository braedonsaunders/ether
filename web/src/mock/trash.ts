/**
 * In-memory fake of the TRaSH Guides and Profilarr (Dictionarry) profile
 * imports (/ether/api/releases/trash, /dictionarry, /arr and /quality-import).
 * Used by mock mode and the tests; never shipped.
 */
import type { ImportFormat, QualityImportPlan, StarrApp, TrashProfile } from "../lib/releases";
import { mediaTypeForApp } from "../lib/releases";
import type { EtherConfig, QualityItem, QualityProfile } from "../lib/types";

type Reply = { status: number; body: unknown };

const ok = (body: unknown, status = 200): Reply => ({ status, body });
const fail = (status: number, code: string, message: string): Reply => ({
  status,
  body: { error: { code, message } },
});

interface FakeFormat {
  id: string;
  name: string;
  scores: Record<string, number>;
  /** Why Ether can't evaluate it, for formats using indexer flags and the like. */
  unsupported?: string;
}

const FORMATS: Record<StarrApp, FakeFormat[]> = {
  radarr: [
    { id: "ed38b889b31be83fda192888e2286d83", name: "BR-DISK", scores: { default: -10000 } },
    { id: "90a6f9a284dff5103f6346090e6280c8", name: "LQ", scores: { default: -10000 } },
    { id: "dc98083864ea246d05a42df0d05f81cc", name: "x265 (HD)", scores: { default: -10000 } },
    { id: "b8cd450cbfa689c0259a01d9e29ba3d6", name: "3D", scores: { default: -10000 } },
    { id: "e7718d7a3ce595f289bfee26adc178f5", name: "Repack/Proper", scores: { default: 5 } },
    {
      id: "c20f169ef63c5f40c2def54abaf4438e",
      name: "WEB Tier 01",
      scores: { default: 1700, "sqp-1-2160p": 1800 },
    },
    {
      id: "923b6abef9b17f937fab56cfcf89e1f1",
      name: "DV (w/o HDR fallback)",
      scores: { default: -10000 },
    },
    {
      id: "0d91270a7255a1e388fa85e959f359d8",
      name: "FreeLeech",
      scores: { default: 0 },
      unsupported: "Uses indexer flags, which Ether doesn't read",
    },
    {
      id: "dictionarry-radarr-2160p-remux",
      name: "2160p Remux",
      scores: { default: 860000 },
    },
    {
      id: "dictionarry-radarr-remux-tier-1",
      name: "Remux Tier 1",
      scores: { default: 485000 },
    },
    {
      id: "dictionarry-radarr-x265",
      name: "x265",
      scores: { default: 20000 },
    },
  ],
  sonarr: [
    { id: "85c61753df5da1fb2aab6f2a47426b09", name: "BR-DISK", scores: { default: -10000 } },
    { id: "9c11cd3f07101cdba90a2d81cf0e56b4", name: "LQ", scores: { default: -10000 } },
    { id: "47435ece6b99a0b477caf360e79ba0bb", name: "x265 (HD)", scores: { default: -10000 } },
    { id: "e6258996055b9fbab7e9cb2f75819294", name: "WEB Tier 01", scores: { default: 1700 } },
    {
      id: "dictionarry-sonarr-2160p-remux",
      name: "2160p Remux",
      scores: { default: 860000 },
    },
    {
      id: "dictionarry-sonarr-x265",
      name: "x265",
      scores: { default: 25000 },
    },
  ],
};

interface FakeProfile extends TrashProfile {
  items: { name: string; allowed: boolean; items?: string[] }[];
  minFormatScore: number;
  language?: string;
  formatItems: Record<string, string>;
}

function formatItems(app: StarrApp, names: string[]): Record<string, string> {
  return Object.fromEntries(
    names.map((n) => [n, FORMATS[app].find((f) => f.name === n)?.id ?? `missing-${n}`]),
  );
}

const WEB = (h: string) => ({
  name: `WEB ${h}`,
  allowed: true,
  items: [`WEBRip-${h}`, `WEBDL-${h}`],
});

const PROFILES: Record<StarrApp, FakeProfile[]> = {
  radarr: [
    {
      id: "hd-bluray-web",
      name: "HD Bluray + WEB",
      description: "If you prefer 720p/1080p Bluray encodes.\nSize: 6-15 GB for a 1080p movie.",
      group: 1,
      url: "https://trash-guides.info/Radarr/radarr-setup-quality-profiles/",
      formats: 6,
      defaultFormats: 12,
      items: [
        { name: "Bluray-1080p", allowed: true },
        WEB("1080p"),
        { name: "Bluray-720p", allowed: true },
        { name: "Raw-HD", allowed: false },
      ],
      minFormatScore: 0,
      language: "Original",
      formatItems: formatItems("radarr", [
        "BR-DISK",
        "LQ",
        "x265 (HD)",
        "3D",
        "Repack/Proper",
        "FreeLeech",
      ]),
    },
    {
      id: "uhd-bluray-web",
      name: "UHD Bluray + WEB",
      description: "If you prefer 2160p Bluray encodes.",
      group: 1,
      formats: 4,
      items: [{ name: "Bluray-2160p", allowed: true }, WEB("2160p")],
      minFormatScore: 0,
      language: "Original",
      formatItems: formatItems("radarr", ["BR-DISK", "LQ", "3D", "DV (w/o HDR fallback)"]),
    },
    {
      id: "sqp-1-2160p",
      name: "[SQP] SQP-1 (2160p)",
      description:
        "This Special Quality Profile is an advanced Quality Profile designed for a specific use case.",
      group: 98,
      scoreSet: "sqp-1-2160p",
      formats: 3,
      defaultFormats: 32,
      items: [
        { name: "Bluray-2160p", allowed: true },
        WEB("2160p"),
        { name: "SDTV", allowed: true },
      ],
      minFormatScore: 1000,
      language: "Original",
      formatItems: formatItems("radarr", ["BR-DISK", "WEB Tier 01", "DV (w/o HDR fallback)"]),
    },
    {
      id: "impossible",
      name: "Needs a perfect release",
      description: "A profile whose minimum score no release can reach.",
      group: 99,
      formats: 1,
      defaultFormats: 0,
      items: [{ name: "Bluray-1080p", allowed: true }],
      minFormatScore: 100,
      formatItems: formatItems("radarr", ["LQ"]),
    },
  ],
  sonarr: [
    {
      id: "web-1080p",
      name: "WEB-1080p",
      description: "720p/1080p WEBDL with a fallback to 720p.",
      group: 1,
      formats: 4,
      items: [WEB("1080p"), WEB("720p")],
      minFormatScore: 0,
      formatItems: formatItems("sonarr", ["BR-DISK", "LQ", "x265 (HD)", "WEB Tier 01"]),
    },
    {
      id: "web-2160p",
      name: "WEB-2160p",
      description: "2160p WEBDL with a fallback to 1080p.",
      group: 1,
      formats: 2,
      items: [WEB("2160p"), WEB("1080p")],
      minFormatScore: 0,
      formatItems: formatItems("sonarr", ["BR-DISK", "LQ"]),
    },
  ],
};

const DICTIONARRY_PROFILES: Record<StarrApp, FakeProfile[]> = {
  radarr: [
    {
      id: "2160p-remux",
      name: "2160p Remux",
      description:
        "2160p Remux utilizes Video / Audio Formats to prioritise high quality lossless copies of UHD Blurays.",
      group: 1,
      url: "https://dictionarry.dev",
      formats: 2,
      items: [
        {
          name: "2160p Remux",
          allowed: true,
          items: ["Remux-2160p", "Bluray-2160p", "WEBDL-2160p", "Remux-1080p", "SDTV"],
        },
      ],
      minFormatScore: 200000,
      formatItems: formatItems("radarr", ["2160p Remux", "Remux Tier 1"]),
    },
    {
      id: "1080p-efficient",
      name: "1080p Efficient",
      description: "1080p Efficient targets high quality x265 Bluray and WEB Encodes.",
      group: 2,
      url: "https://dictionarry.dev",
      formats: 1,
      items: [
        {
          name: "1080p Efficient",
          allowed: true,
          items: ["Bluray-1080p", "WEBDL-1080p", "WEBRip-1080p", "SDTV"],
        },
      ],
      minFormatScore: 200000,
      formatItems: formatItems("radarr", ["x265"]),
    },
  ],
  sonarr: [
    {
      id: "2160p-remux",
      name: "2160p Remux",
      description:
        "2160p Remux utilizes Video / Audio Formats to prioritise high quality lossless copies of UHD Blurays.",
      group: 1,
      url: "https://dictionarry.dev",
      formats: 1,
      items: [
        {
          name: "2160p Remux",
          allowed: true,
          items: ["Bluray-2160p Remux", "Bluray-2160p", "WEBDL-2160p"],
        },
      ],
      minFormatScore: 200000,
      formatItems: formatItems("sonarr", ["2160p Remux"]),
    },
    {
      id: "1080p-efficient",
      name: "1080p Efficient",
      description: "1080p Efficient targets high quality x265 Bluray and WEB Encodes.",
      group: 2,
      url: "https://dictionarry.dev",
      formats: 1,
      items: [
        {
          name: "1080p Efficient",
          allowed: true,
          items: ["Bluray-1080p", "WEBDL-1080p", "WEBRip-1080p"],
        },
      ],
      minFormatScore: 200000,
      formatItems: formatItems("sonarr", ["x265"]),
    },
  ],
};

const PRESET_HEIGHTS = [2160, 1080, 720, 576, 480, 360];
const PRESET_SOURCES = ["remux", "bluray", "webdl", "webrip", "hdtv", "dvd", "unknown"];

function presetResolutionGroups(maxHeight: number, minHeight: number): QualityItem[] {
  return PRESET_HEIGHTS.filter((h) => h <= maxHeight && (minHeight <= 0 || h >= minHeight)).map(
    (h) => ({
      name: h === 2160 ? "4K (2160p)" : `${h}p`,
      qualities: PRESET_SOURCES.map((src) => `${src}-${h}`),
    }),
  );
}

const PRESETS: QualityProfile[] = [
  {
    name: "4K",
    maxHeight: 2160,
    minHeight: 720,
    allowHdr: true,
    allowDolbyVision: true,
    minSizeMbPerMin: 15,
    maxSizeMbPerMin: 1000,
    preferredLanguages: null,
    audioLanguageMode: "preferred",
    allowCam: false,
    qualityOrder: presetResolutionGroups(2160, 720),
    customFormatScores: {
      "ether:viewer-language": 20000,
      "ether:series-year-differs": -10000,
      "ether:remux": 8000,
      "ether:bluray": 6000,
      "ether:webdl": 4000,
      "ether:webrip": 2000,
      "ether:dv-hdr10": 1500,
      "ether:dv": 1000,
      "ether:hdr10": 500,
    },
  },
  {
    name: "1080p",
    maxHeight: 1080,
    minHeight: 720,
    allowHdr: false,
    allowDolbyVision: false,
    minSizeMbPerMin: 5,
    maxSizeMbPerMin: 150,
    preferredLanguages: null,
    audioLanguageMode: "preferred",
    allowCam: false,
    qualityOrder: presetResolutionGroups(1080, 720),
    customFormatScores: {
      "ether:viewer-language": 10000,
      "ether:series-year-differs": -5000,
      "ether:webdl": 4000,
      "ether:bluray": 3000,
      "ether:webrip": 2000,
      "ether:hdtv": 1000,
    },
  },
  {
    name: "720p",
    maxHeight: 720,
    minHeight: 480,
    allowHdr: false,
    allowDolbyVision: false,
    minSizeMbPerMin: 2,
    maxSizeMbPerMin: 60,
    preferredLanguages: null,
    audioLanguageMode: "preferred",
    allowCam: false,
    qualityOrder: presetResolutionGroups(720, 480),
    customFormatScores: {
      "ether:viewer-language": 10000,
      "ether:series-year-differs": -5000,
      "ether:webdl": 4000,
      "ether:webrip": 3000,
      "ether:bluray": 2000,
      "ether:hdtv": 1000,
    },
  },
];

function slugDbId(raw: string): string {
  return raw
    .trim()
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, "-")
    .replace(/^-+|-+$/g, "");
}

function normalizeMockDatabase(repoRaw: string, branchRaw: string) {
  const raw = repoRaw.trim();
  let branch = branchRaw.trim();
  let u: URL;
  try {
    u = new URL(raw);
  } catch {
    return { error: "enter https://github.com/<owner>/<repo> or an https .tar.gz URL" };
  }
  if (u.protocol !== "https:" || !u.hostname || u.username || u.password) {
    return { error: "enter https://github.com/<owner>/<repo> or an https .tar.gz URL" };
  }
  if (u.hostname.toLowerCase() === "github.com") {
    const parts = u.pathname
      .replace(/^\/+|\/+$/g, "")
      .split("/")
      .filter(Boolean);
    if (parts.length < 2) return { error: "enter https://github.com/<owner>/<repo>" };
    const owner = parts[0]!;
    const repoName = parts[1]!.replace(/\.git$/i, "");
    if (!repoName) return { error: "enter https://github.com/<owner>/<repo>" };
    if (parts.length >= 4 && parts[2] === "tree") {
      const treeBranch = parts.slice(3).join("/");
      if (!branch && treeBranch) branch = treeBranch;
    } else if (parts.length !== 2) {
      return { error: "enter https://github.com/<owner>/<repo>" };
    }
    if (!branch) branch = "v2";
    if (/[\s?#]|\.\./.test(branch)) return { error: "branch name is not valid" };
    return {
      id: slugDbId(`${owner}-${repoName}`),
      name: repoName,
      repo: `https://github.com/${owner}/${repoName}`,
      branch,
    };
  }
  const lower = u.pathname.toLowerCase();
  if (!lower.endsWith(".tar.gz") && !lower.endsWith(".tgz")) {
    return { error: "enter https://github.com/<owner>/<repo> or an https .tar.gz URL" };
  }
  const base = u.pathname.split("/").pop() ?? "";
  const name = base.replace(/\.(tar\.gz|tgz)$/i, "") || u.hostname;
  return {
    id: slugDbId(`${u.hostname}-${name}`),
    name,
    repo: raw,
    branch,
  };
}

const CUSTOM_DB_PROFILES: Record<StarrApp, FakeProfile[]> = {
  radarr: [
    ...DICTIONARRY_PROFILES.radarr,
    {
      id: "1080p-anime-fork",
      name: "1080p Anime Fork",
      description: "Custom fork profile tuned for dual-audio anime movies.",
      group: 2,
      url: "https://dictionarry.dev",
      formats: 1,
      items: [
        {
          name: "1080p Anime Fork",
          allowed: true,
          items: ["Bluray-1080p", "WEBDL-1080p"],
        },
      ],
      minFormatScore: 100,
      formatItems: formatItems("radarr", ["x265"]),
    },
  ],
  sonarr: [
    ...DICTIONARRY_PROFILES.sonarr,
    {
      id: "1080p-anime-fork",
      name: "1080p Anime Fork",
      description: "Custom fork profile tuned for dual-audio anime episodes.",
      group: 2,
      url: "https://dictionarry.dev",
      formats: 1,
      items: [
        {
          name: "1080p Anime Fork",
          allowed: true,
          items: ["Bluray-1080p", "WEBDL-1080p"],
        },
      ],
      minFormatScore: 100,
      formatItems: formatItems("sonarr", ["x265"]),
    },
  ],
};

/** What a connected Radarr or Sonarr has. */
const ARR_PROFILES: Record<StarrApp, FakeProfile[]> = {
  radarr: [
    {
      id: "1",
      name: "HD-1080p",
      formats: 2,
      items: [{ name: "Bluray-1080p", allowed: true }, WEB("1080p")],
      minFormatScore: 0,
      language: "Original",
      formatItems: formatItems("radarr", ["LQ", "FreeLeech"]),
    },
    {
      id: "2",
      name: "Ultra-HD",
      formats: 1,
      items: [{ name: "Remux-2160p", allowed: true }, WEB("2160p")],
      minFormatScore: 0,
      language: "Original",
      formatItems: formatItems("radarr", ["LQ"]),
    },
    {
      id: "3",
      name: "SD",
      formats: 0,
      items: [{ name: "SDTV", allowed: true }],
      minFormatScore: 0,
      formatItems: {},
    },
  ],
  sonarr: [
    {
      id: "1",
      name: "HD-1080p",
      formats: 1,
      items: [{ name: "Bluray-1080p Remux", allowed: true }, WEB("1080p")],
      minFormatScore: 0,
      formatItems: formatItems("sonarr", ["LQ"]),
    },
  ],
};

const SOURCE_ORDER = ["remux", "bluray", "webdl", "webrip", "hdtv", "dvd"];

/** "WEBDL-1080p" → ["webdl", 1080]; null for qualities Ether has no equivalent for. */
function parseQuality(name: string): [string, number] | null {
  let [src = "", res = ""] = name.split("-");
  if (/ remux$/i.test(res)) [src, res] = ["remux", res.replace(/ remux$/i, "")];
  const source = {
    webdl: "webdl",
    webrip: "webrip",
    bluray: "bluray",
    remux: "remux",
    hdtv: "hdtv",
    dvd: "dvd",
  }[src.toLowerCase()];
  if (!source) return null;
  const height = res ? Number.parseInt(res, 10) : 480;
  return Number.isFinite(height) && height > 0 ? [source, height] : null;
}

type Native = Pick<
  FakeProfile,
  "name" | "items" | "minFormatScore" | "language" | "formatItems"
> & {
  trash_score_set?: string;
};

function plan(
  app: StarrApp,
  native: Native,
  scoreSet: string | undefined,
  config: EtherConfig,
  meta: { id?: string; source?: "trash" | "dictionarry" | "" } = {},
): QualityImportPlan | Reply {
  const allowed: string[] = [];
  const qualityOrder: QualityItem[] = [];
  const sources: string[] = [];
  const skipped: string[] = [];
  let min = 0;
  let max = 0;
  for (const item of native.items ?? []) {
    if (!item.allowed) continue;
    const group: string[] = [];
    const order: string[] = [];
    for (const q of item.items?.length ? item.items : [item.name]) {
      const parsed = parseQuality(q);
      if (!parsed) {
        skipped.push(q);
        continue;
      }
      const [source, height] = parsed;
      allowed.push(`${source}-${height}`);
      if (!order.includes(`${source}-${height}`)) order.push(`${source}-${height}`);
      if (!sources.includes(source) && !group.includes(source)) group.push(source);
      min = min ? Math.min(min, height) : height;
      max = Math.max(max, height);
    }
    sources.push(...group.sort((a, b) => SOURCE_ORDER.indexOf(a) - SOURCE_ORDER.indexOf(b)));
    if (order.length) qualityOrder.push({ name: item.name, qualities: order });
  }
  if (!allowed.length)
    return fail(400, "invalid", "None of its enabled qualities can be streamed.");
  const resolver = config.resolver as { customFormats?: { trash_id?: string; name?: string }[] };
  const have = new Set((resolver.customFormats ?? []).map((f) => f.trash_id || f.name));
  const formats: ImportFormat[] = Object.entries(native.formatItems ?? {}).map(([name, id]) => {
    const def = FORMATS[app].find((f) => f.id === id);
    if (!def) return { id, name, score: 0, status: "missing", reason: "Not found in TRaSH Guides" };
    const score = (scoreSet ? def.scores[scoreSet] : undefined) ?? def.scores.default ?? 0;
    if (have.has(id)) return { id, name: def.name, score, status: "present" };
    if (def.unsupported)
      return { id, name: def.name, score, status: "unsupported", reason: def.unsupported };
    return { id, name: def.name, score, status: "add" };
  });
  formats.sort((a, b) => b.score - a.score || a.name.localeCompare(b.name));
  const names = new Set((config.quality.profiles ?? []).map((p) => p.name));
  let name = native.name;
  for (let i = 2; names.has(name); i++) name = `${native.name} (${i})`;
  const uhd = max >= 2160;
  const profile: QualityProfile = {
    name,
    maxHeight: max,
    minHeight: min,
    allowHdr: uhd,
    allowDolbyVision: uhd,
    minSizeMbPerMin: 5,
    maxSizeMbPerMin: 0,
    preferredLanguages: null,
    language: native.language?.trim().toLowerCase() || null,
    allowCam: false,
    allowedQualities: allowed,
    qualityOrder,
    minCustomFormatScore: native.minFormatScore ?? 0,
    customFormatScores: Object.fromEntries(
      formats
        .filter((f) => f.status === "present" || f.status === "add")
        .map((f) => [f.id, f.score]),
    ),
  };
  const warnings: string[] = [];
  if (skipped.length)
    warnings.push(
      `Left out ${skipped.join(", ")}: Ether has no equivalent for ${skipped.length === 1 ? "this quality" : "these qualities"}.`,
    );
  const lost = formats.filter((f) => f.status === "unsupported" || f.status === "missing").length;
  if (lost)
    warnings.push(
      `${lost} custom ${lost === 1 ? "format" : "formats"} can't be imported and won't score releases for this profile.`,
    );
  const best = formats
    .filter((f) => f.status === "present" || f.status === "add")
    .reduce((sum, f) => sum + Math.max(0, f.score), 0);
  const minScore = native.minFormatScore ?? 0;
  if (minScore > best)
    warnings.push(
      `This profile prefers a score of ${minScore}; Ether will use the best available release while keeping hard rules.`,
    );
  return {
    app,
    source: meta.source ?? "trash",
    profileId: meta.id,
    mediaType: mediaTypeForApp(app),
    profile,
    scoreSet,
    formats,
    skippedQualities: skipped,
    warnings,
  };
}

function isReply(v: QualityImportPlan | Reply): v is Reply {
  return "status" in v && "body" in v;
}

function app(v: unknown): StarrApp | null {
  return v === "radarr" || v === "sonarr" ? v : null;
}

export function createTrashMock() {
  function resolve(body: Record<string, unknown>, config: EtherConfig): QualityImportPlan | Reply {
    let a = app(body.app);
    if (!a) return fail(400, "invalid", "app must be radarr or sonarr");
    const noSync = body.sync === false;
    if (body.source === "dictionarry") {
      const dbId = typeof body.database === "string" ? body.database.trim() : "";
      if (dbId && !(config.quality.databases ?? []).some((d) => d.id === dbId)) {
        return fail(404, "not_found", "no such profile database");
      }
      const catalog = dbId ? CUSTOM_DB_PROFILES[a] : DICTIONARRY_PROFILES[a];
      const p = catalog.find((x) => x.id === body.profile);
      if (!p) return fail(404, "not_found", "Profilarr (Dictionarry) has no such profile");
      const out = plan(a, p, p.scoreSet, config, { id: p.id, source: "dictionarry" });
      if (!isReply(out)) {
        if (dbId) out.database = dbId;
        if (noSync) out.noSync = true;
      }
      return out;
    }
    if (typeof body.json === "string" && body.json.trim()) {
      let native: Native;
      try {
        native = JSON.parse(body.json) as Native;
      } catch {
        return fail(400, "invalid", "Not valid profile JSON.");
      }
      if (!native?.name || !Array.isArray(native.items) || !native.items.length)
        return fail(400, "invalid", "Name and items are required.");
      if (JSON.stringify(native.items).includes(" Remux")) a = "sonarr";
      return plan(a, native, native.trash_score_set, config, { source: "" });
    }
    const p = PROFILES[a].find((x) => x.id === body.profile);
    if (!p) return fail(404, "not_found", "TRaSH Guides has no such profile");
    const out = plan(a, p, p.scoreSet, config, { id: p.id, source: "trash" });
    if (!isReply(out) && noSync) out.noSync = true;
    return out;
  }

  function arr(
    method: string,
    seg: string[],
    b: Record<string, unknown>,
    config: EtherConfig,
    connections: { id: string; kind: string; name: string; disabled?: boolean }[],
  ): Reply {
    const usable = connections.filter((c) => !c.disabled);
    if (method === "GET" && seg.length === 2) {
      return ok({ items: usable.map((c) => ({ id: c.id, app: c.kind, name: c.name })) });
    }
    const a = app(usable.find((c) => c.id === seg[2])?.kind);
    if (!a) return fail(404, "not_found", "no such Radarr or Sonarr connection");
    if (method === "GET" && seg[3] === "profiles") {
      return ok({ items: ARR_PROFILES[a].map(({ id, name, formats }) => ({ id, name, formats })) });
    }
    const planned = (id: string) => {
      const p = ARR_PROFILES[a].find((x) => x.id === id);
      return p
        ? plan(a, p, undefined, config, { id, source: "" })
        : fail(400, "invalid", "The connection has no such profile.");
    };
    const problem = (r: Reply) => (r.body as { error: { message: string } }).error.message;
    if (seg[3] === "preview") {
      return ok({
        items: (b.profiles as string[]).map((id) => {
          const p = planned(id);
          return isReply(p) ? { id, error: problem(p) } : { id, plan: p };
        }),
      });
    }
    const names: string[] = [];
    for (const { id, name } of b.profiles as { id: string; name: string }[]) {
      const p = planned(id);
      if (isReply(p)) return p;
      config.quality.profiles = [...(config.quality.profiles ?? []), { ...p.profile, name }];
      names.push(name);
    }
    return ok({ names, formatsAdded: 0 });
  }

  function handle(
    method: string,
    seg: string[],
    body: unknown,
    config: EtherConfig,
    q?: URLSearchParams,
    connections: { id: string; kind: string; name: string; disabled?: boolean }[] = [],
  ): Reply | null {
    if (seg[0] !== "releases") return null;
    const b = (body ?? {}) as Record<string, unknown>;
    if (seg[1] === "arr") return arr(method, seg, b, config, connections);
    if (method === "GET" && seg[1] === "presets" && seg.length === 2) {
      return ok({ items: structuredClone(PRESETS) });
    }
    if (
      method === "POST" &&
      seg[1] === "quality-databases" &&
      seg[2] === "check" &&
      seg.length === 3
    ) {
      const norm = normalizeMockDatabase(String(b.repo ?? ""), String(b.branch ?? ""));
      if ("error" in norm) return ok({ ok: false, error: norm.error });
      if (norm.repo.includes("/missing/") || norm.repo.includes("/invalid")) {
        return ok({ ok: false, error: "database archive not found" });
      }
      return ok({
        ok: true,
        id: norm.id,
        name: norm.name,
        repo: norm.repo,
        branch: norm.branch,
        profiles: CUSTOM_DB_PROFILES.radarr.length,
      });
    }
    if (method === "GET" && seg[1] === "trash" && seg[3] === "profiles" && seg.length === 4) {
      const a = app(seg[2]);
      if (!a) return fail(400, "invalid", "app must be radarr or sonarr");
      return ok({
        items: PROFILES[a].map(
          ({ items: _i, minFormatScore: _m, language: _l, formatItems: _f, ...summary }) => summary,
        ),
      });
    }
    if (method === "GET" && seg[1] === "dictionarry" && seg[3] === "profiles" && seg.length === 4) {
      const a = app(seg[2]);
      if (!a) return fail(400, "invalid", "app must be radarr or sonarr");
      const dbId = q?.get("database")?.trim() ?? "";
      if (dbId && !(config.quality.databases ?? []).some((d) => d.id === dbId)) {
        return fail(404, "not_found", "no such profile database");
      }
      const catalog = dbId ? CUSTOM_DB_PROFILES[a] : DICTIONARRY_PROFILES[a];
      return ok({
        items: catalog.map(
          ({ items: _i, minFormatScore: _m, language: _l, formatItems: _f, ...summary }) => summary,
        ),
      });
    }
    const route = `${method} /${seg.slice(1).join("/")}`;
    if (route === "POST /quality-import/preview") {
      const p = resolve(b, config);
      return isReply(p) ? p : ok(p);
    }
    if (route === "POST /quality-import") {
      const p = resolve(b, config);
      if (isReply(p)) return p;
      if (p.unusable) return fail(400, "invalid", `This profile can't be imported: ${p.unusable}`);
      const name = String(b.name ?? "").trim() || p.profile.name;
      const profiles = config.quality.profiles ?? [];
      if (profiles.some((x) => x.name === name))
        return fail(
          409,
          "exists",
          `A profile named "${name}" already exists; choose another name.`,
        );
      const resolver = config.resolver as { customFormats?: unknown[] };
      const added = p.formats
        .filter((f) => f.status === "add")
        .map((f) => ({
          trash_id: f.id,
          name: f.name,
          trash_scores: { default: f.score },
          specifications: [],
          ...(p.app === "sonarr" ? { app: "sonarr" } : {}),
        }));
      resolver.customFormats = [...(resolver.customFormats ?? []), ...added];
      config.quality.profiles = [
        ...profiles,
        {
          ...p.profile,
          name,
          ...(p.source
            ? {
                import: {
                  source: p.source,
                  app: p.app,
                  profile: p.profileId ?? "",
                  ...(p.database ? { database: p.database } : {}),
                  ...(p.noSync ? { noSync: true } : {}),
                  ...(p.trashId ? { trashId: p.trashId } : {}),
                  ...(p.scoreSet ? { scoreSet: p.scoreSet } : {}),
                },
              }
            : {}),
        },
      ];
      return ok({ name, formatsAdded: added.length });
    }
    if (route === "POST /quality/sync") {
      const profiles = config.quality.profiles ?? [];
      const imported = profiles.filter((p) => p.import?.source && !p.import.noSync);
      for (const p of imported) p.import!.syncedAt = new Date().toISOString();
      config.quality.sync = {
        ...(config.quality.sync ?? { enabled: false }),
        lastRun: new Date().toISOString(),
        lastError: "",
      };
      return ok({
        profilesUpdated: imported.length,
        formatsAdded: 2,
        formatsUpdated: 1,
        formatsRemoved: 0,
        warnings: imported.length ? [] : ["No imported profiles to sync yet."],
      });
    }
    return null;
  }

  return { handle };
}
