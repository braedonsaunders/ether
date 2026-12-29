import type { KeptCopyAnswer, KeptCopyTitle } from "../lib/keptUpgrade";

type Upgrade = NonNullable<KeptCopyTitle["upgrade"]>;

/** `?keptCopy=`: how the copy of every kept film and episode is. Without it nothing is kept. */
const STANDINGS = {
  below: { state: "below", why: "quality" },
  score: { state: "below", why: "score" },
  reached: { state: "reached" },
  unlisted: { state: "reached", why: "unlisted" },
  none: { state: "none" },
  off: { state: "off" },
  target: { state: "unknown", why: "unknown-target" },
  copy: { state: "unknown", why: "unknown-copy" },
  // Searches that the server refuses, or that find something.
  picked: { state: "below", why: "quality" },
  frozen: { state: "below", why: "quality" },
  better: { state: "below", why: "quality" },
} satisfies Record<string, Upgrade>;
export type KeptCopyScene = keyof typeof STANDINGS;
export const KEPT_COPY_SCENES = Object.keys(STANDINGS) as KeptCopyScene[];

type Answer = { status: number; body: unknown };
const refuse = (status: number, code: string): Answer => ({
  status,
  body: { error: { code, message: code } },
});

/** The read and the Search of one kept title, as docs/admin-api.md has them. */
export function createKeptCopyMock(scene?: KeptCopyScene) {
  let picked = scene === "picked";
  let release = "Example.2026.1080p.WEB-DL.DDP5.1.H.264-GROUP";
  let upgrade: Upgrade | undefined = scene && { ...STANDINGS[scene] };
  let history: NonNullable<KeptCopyAnswer["history"]> = [];
  /** Reads until a search is over. */
  let left = 0;
  return (method: string, seg: string[], details: boolean): Answer | undefined => {
    if (seg[0] !== "kept" || !seg[1]) return undefined;
    // Keys of films and episodes begin with 1 and 4.
    if (!upgrade || !/^[14]/.test(seg[1])) return refuse(404, "not_found");
    if (method === "POST" && seg[2] === "search") {
      if (picked) return refuse(409, "picked");
      if (scene === "frozen") return refuse(409, "account_frozen");
      if (left) return refuse(409, "busy");
      left = 3;
      return { status: 200, body: { batch: "search" } };
    }
    if (method === "DELETE" && seg[2] === "pick") {
      if (!picked) return refuse(409, "no_pick");
      picked = false;
      return { status: 200, body: { cleared: true } };
    }
    if (method !== "GET" || seg[2]) return refuse(404, "not_found");
    if (left && !--left) {
      const at = new Date().toISOString();
      if (scene === "better") {
        release = "Example.2026.2160p.UHD.BluRay.REMUX.HDR.HEVC-GROUP";
        upgrade = { state: "reached" };
        history = [{ event: "replaced", at, result: "quality" }, ...history];
      } else history = [{ event: "searched", at, result: "none-better" }, ...history];
    }
    const title: KeptCopyTitle = {
      key: seg[1],
      state: "ready",
      upgrade: left ? { ...upgrade, searching: true } : upgrade,
      release: { name: release },
      ...(picked ? { pick: { status: "failed" } } : {}),
    };
    const body: KeptCopyAnswer = {
      keeps: [{ profile: "1080p", titles: [title] }],
      ...(details ? { history } : {}),
    };
    return { status: 200, body };
  };
}
