import { confirmDialog } from "@braedonsaunders/appkit-ui";
import { localized, t } from "../i18n";
import { ApiError, apiFetch } from "./api";
import { formatDateTime } from "./format";
import type { AdminsSession } from "./admins";

/** The three states a kept title shows. */
export type KeptKind = "ready" | "not-held" | "needs-you";

export interface KeptCopy {
  /** The configured provider ID; shown only when the account has no name. */
  account: string;
  name?: string;
  service: string;
  origin: string;
  seenAt?: string;
}

/** The fields of the job diagnostics the details panel shows. */
export interface KeptJob {
  tried?: number;
  adds?: number;
  selectionStop?: string;
  waitingSince?: string;
}

/** One kept film or episode as /kept reports it. */
export interface KeptTitle {
  key: string;
  state: string;
  working: boolean;
  found: boolean;
  unverified: boolean;
  nextAt?: string;
  release?: { name: string; size: number };
  places?: { service: string }[];
  confirmedAt?: string;
  // details=1 only
  boundAt?: string;
  boundBy?: string;
  matchesPin?: boolean;
  infoHash?: string;
  copies?: KeptCopy[];
  job?: KeptJob;
}

export interface KeptKeep {
  keepId: number;
  key: string;
  mine: boolean;
  keptByOthers: boolean;
  title?: string;
  year?: number;
  showTitle?: string;
  season?: number;
  episode?: number;
  createdAt?: string;
  titles: KeptTitle[];
}

export interface KeptPage {
  keeps: KeptKeep[];
  next?: string;
  attention?: boolean;
  attentionPending?: boolean;
}

export const keptApi = {
  list: (q: { after?: string; attention: boolean; limit: number }, signal?: AbortSignal) => {
    const p = new URLSearchParams({ limit: String(q.limit) });
    if (q.attention) p.set("attention", "1");
    if (q.after) p.set("after", q.after);
    return apiFetch<KeptPage>(`/kept?${p}`, { signal });
  },
  title: (key: string, details: boolean, signal?: AbortSignal) =>
    apiFetch<KeptPage>(`/kept/${encodeURIComponent(key)}${details ? "?details=1" : ""}`, {
      signal,
    }),
  keep: (key: string, signal?: AbortSignal) =>
    apiFetch<{ keepId: number; key: string }>(`/kept/${encodeURIComponent(key)}`, {
      method: "PUT",
      signal,
    }),
  unkeep: (key: string, signal?: AbortSignal) =>
    apiFetch<{ removed: boolean; stillKept: boolean }>(`/kept/${encodeURIComponent(key)}`, {
      method: "DELETE",
      signal,
    }),
  act: (key: string, action: "retry" | "search") =>
    apiFetch<{ batch: string }>(`/kept/${encodeURIComponent(key)}/${action}`, { method: "POST" }),
};

/** Reading kept titles needs Sources view; changing them, Sources manage. */
export function keptAccess(admins: AdminsSession | null | undefined) {
  const role = admins?.role;
  const has = (p: string) => !role || !!role.fullAccess || role.permissions.includes(p);
  const manage = has("sources.manage");
  return { view: manage || has("sources.view"), manage };
}

/** ?title= names one catalogue key; the server says whether it can be kept. */
export function keptTitleParam(raw: string | null): string | null | undefined {
  if (raw === null) return undefined;
  return /^[1-9][0-9]{0,18}$/.test(raw) ? raw : null;
}

/** A catalogue key's kind: the digits above the last fifteen. */
const KEY_KIND_BASE = 10n ** 15n;
const KEY_KIND_MOVIE = 1n;
const KEY_KIND_EPISODE = 4n;
/** Allocated episode keys sit inside the local range, exclusive at both ends. */
const ALLOCATED_EPISODE_BASE = 9_007_199_000_000_000n;
const ALLOCATED_EPISODE_END = ALLOCATED_EPISODE_BASE + 250_000_000n;
const INT64_MAX = 2n ** 63n - 1n;

/**
 * The key the Keep API takes for this one, written plainly, or null when the
 * server refuses it. It mirrors internal/admin/kept.go keptKey:
 * core.ParseRatingKey reads the key with strconv.ParseInt (a "+" or "-" sign
 * and leading zeros pass), keptKey refuses zero and below, RatingKey.Valid
 * wants a payload above zero, and RatingKey.Kind must be a film or an
 * episode, allocated episodes included. Shows, seasons, plugin, local and
 * pre-roll keys are not kept, so nothing offers it there.
 */
export function keptKeepKey(raw: string): string | null {
  const m = /^([+-]?)([0-9]+)$/.exec(raw);
  if (!m || m[1] === "-") return null;
  const k = BigInt(m[2]!);
  if (k <= 0n || k > INT64_MAX) return null;
  if (k > ALLOCATED_EPISODE_BASE && k < ALLOCATED_EPISODE_END) return k.toString();
  const kind = k / KEY_KIND_BASE;
  if (kind !== KEY_KIND_MOVIE && kind !== KEY_KIND_EPISODE) return null;
  return k % KEY_KIND_BASE > 0n ? k.toString() : null;
}

// Keep and Stop keeping in flight, by title key, from any view of the title.
const keptWrites = new Map<string, Promise<void>>();

/**
 * The write in flight for this title, if any. It never fails and settles
 * within READ_TIMEOUT_MS, so a view waiting on it waits no longer than that.
 */
export function keptWriteFor(key: string): Promise<void> | undefined {
  return keptWrites.get(key);
}

/**
 * Sends a Keep or Stop keeping for a title with the same bounded life as a
 * read: it fails with an AbortError after READ_TIMEOUT_MS if the server has
 * not answered. Until it settles it is remembered by title key, so another
 * view of the same title waits for it instead of offering the action again.
 */
export function keptWrite<T>(key: string, send: (signal: AbortSignal) => Promise<T>): Promise<T> {
  const timed = timedSignal(new AbortController().signal);
  const write = timed.run(send(timed.ctl.signal)).finally(timed.done);
  const settled = write.then(
    () => undefined,
    () => undefined,
  );
  keptWrites.set(key, settled);
  void settled.then(() => {
    if (keptWrites.get(key) === settled) keptWrites.delete(key);
  });
  return write;
}

/** One title's card on the Kept page. */
export function keptHref(key: string): string {
  return `/releases/kept?${new URLSearchParams({ title: key })}`;
}

/** Asks before the caller's keep goes; nothing on any account is deleted. */
export function confirmUnkeep(name: string): Promise<boolean> {
  return confirmDialog({
    title: t("Stop keeping {title}?", { title: name }),
    message: t("Nothing is deleted from your accounts."),
    confirmLabel: t("Stop keeping"),
  });
}

/** A Keep read that has not answered by then is aborted and counts as failed. */
export const READ_TIMEOUT_MS = 20_000;

/**
 * A read's own signal: aborted with the view that started it, or after
 * READ_TIMEOUT_MS. run() ends the request even if the request ignores it.
 */
export function timedSignal(view: AbortSignal) {
  const ctl = new AbortController();
  let timedOut = false;
  const stop = () => ctl.abort();
  view.addEventListener("abort", stop);
  const timer = window.setTimeout(() => {
    timedOut = true;
    ctl.abort();
  }, READ_TIMEOUT_MS);
  return {
    ctl,
    timedOut: () => timedOut,
    run<T>(request: Promise<T>): Promise<T> {
      return new Promise<T>((resolve, reject) => {
        const quit = () => reject(new DOMException("Aborted", "AbortError"));
        if (ctl.signal.aborted) quit();
        ctl.signal.addEventListener("abort", quit, { once: true });
        request.then(resolve, reject);
      });
    },
    done: () => {
      window.clearTimeout(timer);
      view.removeEventListener("abort", stop);
    },
  };
}

export function keptKind(state: string): KeptKind {
  const kind = state.split("/")[0];
  return kind === "ready" || kind === "needs-you" ? kind : "not-held";
}

export const KEPT_KIND_LABEL = localized((): Record<KeptKind, string> => ({
  ready: t("Ready"),
  "not-held": t("Not held yet"),
  "needs-you": t("Needs you"),
}));

export function keptKindVariant(kind: KeptKind) {
  return kind === "ready" ? "success" : kind === "needs-you" ? "warning" : ("secondary" as const);
}

/**
 * The one plain line under a title's state. It reads only what every reader
 * gets (state, places, confirmedAt, working, found, unverified), so a viewer
 * sees the same line.
 * An idle unproven copy never reads as searching.
 */
export function keptLine(row: KeptTitle): string {
  switch (row.state) {
    case "ready": {
      const places = (row.places ?? []).map((p) => p.service).join(", ");
      const date = row.confirmedAt ? formatDateTime(row.confirmedAt) : "";
      if (places && date) return t("On {places}. Last confirmed {date}.", { places, date });
      if (places) return t("On {places}.", { places });
      if (date) return t("On an account. Last confirmed {date}.", { date });
      return t("On an account.");
    }
    case "not-held/looking":
      if (row.working) return t("Looking for a release.");
      if (row.unverified)
        return t("A copy is on file but not checked yet. Nothing is searching for it.");
      return t("Nothing is searching for it right now.");
    case "not-held/looking-another":
      return t("The kept release was lost or failed. Looking for another.");
    case "not-held/downloading":
      return t("Downloading on an account.");
    case "not-held/waiting":
      return row.found ? t("Found a release, waiting to add it.") : t("Waiting on the account.");
    case "not-held/not-released":
      return t("Not released yet.");
    case "not-held/no-release":
      return t("Nothing found yet.");
    case "not-held/adds-off":
      return t("Adds are off on this server.");
    case "needs-you/nothing-added":
      return t("No release could be added.");
    case "needs-you/gone-from-account":
      return t("The release left your account and nothing is putting it back.");
    case "needs-you/account-full-or-paused":
      return t("An account has been full or paused for too long. Ether keeps trying.");
    case "needs-you/pin-unavailable":
      return t("The pinned release cannot be had.");
    case "needs-you/removed-repeatedly":
      return t("The release was removed from the account again and again.");
    case "needs-you/select-files":
      return t("Ether could not select files for this release.");
  }
  const kind = keptKind(row.state);
  if (kind === "ready") return t("On an account.");
  if (kind === "needs-you") return t("Ether needs you to look at this title.");
  return t("Not on your accounts yet.");
}

/** What a manager can do about a title that needs them, in one sentence. */
export function keptHint(state: string): string | null {
  switch (state) {
    case "needs-you/nothing-added":
    case "needs-you/select-files":
      return t("Search to try other releases.");
    case "needs-you/gone-from-account":
      return t("Search to find it again.");
    case "needs-you/account-full-or-paused":
      return t("Make room on the account or resume it.");
    case "needs-you/pin-unavailable":
      return t("Change or remove the pin under Pinned releases.");
    case "needs-you/removed-repeatedly":
      return t("Check who removes it, then Search.");
  }
  return keptKind(state) === "needs-you" ? t("Search to try again.") : null;
}

/**
 * Search is offered when the title is not being worked on, except on a Ready
 * title (choosing another release comes with the hand pick) and when adds are
 * off on the server. The API itself allows more.
 */
export function canSearch(row: KeptTitle): boolean {
  if (row.working || row.state === "not-held/adds-off") return false;
  return keptKind(row.state) !== "ready";
}

/**
 * Retry runs a timed wait again: any row with a next run, plus "nothing
 * found", which has none. "Adds off" is not offered: trying again changes
 * nothing until the server allows adds. The server still answers busy or not
 * eligible when that changed.
 */
export function canRetry(row: KeptTitle): boolean {
  if (row.working || row.state === "not-held/adds-off") return false;
  return !!row.nextAt || row.state === "not-held/no-release";
}

/** Only the caller's own reason can be removed. */
export function canUnkeep(keep: KeptKeep): boolean {
  return keep.mine;
}

/** A name for the card; a title the catalogue never stored shows its key. */
export function keptName(k: KeptKeep): string {
  if (!k.title) return t("Title {key}", { key: k.key });
  if (k.showTitle && k.season !== undefined && k.episode !== undefined)
    return t("{show} S{season} E{episode} · {title}", {
      show: k.showTitle,
      season: k.season,
      episode: k.episode,
      title: k.title,
    });
  return k.year ? `${k.title} (${k.year})` : k.title;
}

/** An account as the Debrid page names it. */
export function keptAccountName(c: KeptCopy): string {
  if (c.name && c.service) return t("{name} ({service})", { name: c.name, service: c.service });
  return c.name || c.service || c.account;
}

export function keptOrigin(origin: string): string | null {
  switch (origin) {
    case "matched":
      return t("It was already on the account.");
    case "added":
      return t("Ether added it.");
    case "served":
      return t("The service serves it without an account item.");
  }
  return null;
}

export function keptHowChosen(boundBy: string | undefined): string | null {
  switch (boundBy) {
    case "pick":
      return t("Chosen by you");
    case "match":
      return t("Matched to a copy already on the account");
    case "add":
      return t("Added by Ether");
    case "delivery":
      return t("Taken from what was played");
  }
  return null;
}

/**
 * Why a file selection stopped. The server records a short
 * English reason; the known ones read as a plain sentence, anything else as a
 * general line.
 */
export function keptSelectionStop(reason: string): string {
  switch (reason) {
    case "selection unavailable on this installation":
      return t("This server cannot choose files on that account.");
    case "selections spent":
      return t("Ether used up its tries at choosing files for this release.");
    case "creation not confirmed":
      return t("The account did not confirm it took the release.");
  }
  return t("File selection stopped.");
}

/** An action's refusal in one plain line; anything else is an error. */
export function keptRefusal(e: unknown): string | null {
  if (!(e instanceof ApiError)) return null;
  if (e.code === "busy") return t("This title is still being worked on. Try again when it stops.");
  if (e.code === "not_eligible") return t("There is nothing to try again. Use Search instead.");
  if (e.code === "keep_upgrading") return t("Keep is finishing an upgrade. Try again shortly.");
  if (e.status === 404) return t("This title is no longer kept.");
  return null;
}

export const POLL_MS = 5000;
export const POLL_FOR_MS = 10 * 60_000;
export const POLL_MAX_CARDS = 8;
export const DUE_SLACK_MS = 2000;

/**
 * What the page refreshes next, from the cards on it. Working cards are
 * read every POLL_MS (at most POLL_MAX_CARDS) while the polling window is
 * open; a timed wait is read once at its nextAt, once per distinct value
 * (armed holds "key@nextAt" already read successfully). Passive waits and
 * Ready cards never refresh. Hidden pages refresh nothing. The page reads one
 * round at a time and caps each round at POLL_MAX_CARDS, timed waits
 * included.
 */
export function pollPlan(
  rows: KeptTitle[],
  o: { now: number; hidden: boolean; windowOpen: boolean; armed: ReadonlySet<string> },
): { working: string[]; due?: { at: number; keys: string[]; marks: string[] } } {
  if (o.hidden) return { working: [] };
  const working = o.windowOpen
    ? rows
        .filter((r) => r.working)
        .slice(0, POLL_MAX_CARDS)
        .map((r) => r.key)
    : [];
  let due: { at: number; keys: string[]; marks: string[] } | undefined;
  for (const r of rows) {
    if (r.working || !r.nextAt) continue;
    const at = Date.parse(r.nextAt);
    const mark = `${r.key}@${r.nextAt}`;
    if (!Number.isFinite(at) || o.armed.has(mark)) continue;
    if (!due || at < due.at) due = { at, keys: [r.key], marks: [mark] };
    else if (at === due.at) {
      due.keys.push(r.key);
      due.marks.push(mark);
    }
  }
  return due ? { working, due } : { working };
}
