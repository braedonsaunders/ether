/**
 * Problems: what went wrong on the server, grouped into situations
 * (internal/problems). Owners and administrators only.
 */
import { t } from "../i18n";
import { API_BASE, apiBlob, apiFetch } from "./api";
import type { HealthLevel } from "./health";
import { decisionErrorSummary } from "./quality-fallback";

export type ProblemCategory = "playback" | "sources" | "server" | "reports";
export type ProblemSeverity = "info" | "warning" | "error" | "critical";
export type ProblemStatus = "open" | "resolved" | "muted";

export interface ProblemAffected {
  viewers?: string[];
  titles?: string[];
  devices?: string[];
  sources?: string[];
  nodes?: string[];
}

export interface Problem {
  id: number;
  ref: string;
  key: string;
  category: ProblemCategory;
  cause: string;
  subject?: string;
  title: string;
  severity: ProblemSeverity;
  status: ProblemStatus;
  count: number;
  recurrences?: number;
  firstSeen: string;
  lastSeen: string;
  statusAt?: string;
  lastError?: string;
  summary?: string;
  affected: ProblemAffected;
}

export interface ProblemCounts {
  open: number;
  critical: number;
  error: number;
  warning: number;
  info: number;
  muted: number;
}

export interface ProblemBrief {
  ref: string;
  title: string;
  category: ProblemCategory;
  cause: string;
  subject?: string;
  severity: ProblemSeverity;
  count: number;
  lastSeen: string;
}

/** The dashboard's "problems" section. */
export interface ProblemsSummary extends ProblemCounts {
  recent: ProblemBrief[];
  dropped?: number;
}

export interface ProblemsPage {
  situations: Problem[];
  summary: ProblemsSummary;
}

export interface ProblemLogLine {
  at: string;
  level: string;
  message: string;
  attrs?: string;
}

export interface ProblemOccurrence {
  id: number;
  situationId: number;
  at: string;
  kind: string;
  repeats: number;
  summary?: string;
  error?: string;
  viewerId?: number;
  viewer?: string;
  ratingKey?: number;
  title?: string;
  releaseId?: string;
  details: {
    device?: string;
    app?: string;
    release?: string;
    source?: string;
    sessionId?: string;
    stage?: string;
    node?: string;
    logs?: ProblemLogLine[];
  };
}

export interface ProblemTimelineItem {
  at: string;
  type: "occurrence" | "status" | "play" | "log";
  kind?: string;
  level?: string;
  message: string;
  detail?: string;
  viewer?: string;
  title?: string;
  playId?: string;
  repeats?: number;
}

export interface ProblemFix {
  id: string;
  href?: string;
}

export interface ProblemDetail {
  situation: Problem;
  timeline: ProblemTimelineItem[];
  occurrences: ProblemOccurrence[];
  errors: string[];
  fixes: ProblemFix[];
  related: Problem[];
}

export interface ProblemFilter {
  status: ProblemStatus | "all";
  category: ProblemCategory | "";
  severity: ProblemSeverity | "";
  /** Last seen within this many hours; empty for any time. */
  hours: string;
  q: string;
}

export const PROBLEM_CATEGORIES: ProblemCategory[] = ["playback", "sources", "server", "reports"];
export const PROBLEM_SEVERITIES: ProblemSeverity[] = ["critical", "error", "warning", "info"];

export function problemsQuery(f: Partial<ProblemFilter>): string {
  const q = new URLSearchParams();
  if (f.status) q.set("status", f.status);
  if (f.category) q.set("category", f.category);
  if (f.severity) q.set("severity", f.severity);
  if (f.hours) q.set("hours", f.hours);
  if (f.q?.trim()) q.set("q", f.q.trim());
  const s = q.toString();
  return s ? `?${s}` : "";
}

export function fetchProblems(f: Partial<ProblemFilter>, signal?: AbortSignal) {
  return apiFetch<ProblemsPage>(`/problems/${problemsQuery(f)}`, { signal });
}

export function fetchProblem(ref: string, signal?: AbortSignal) {
  return apiFetch<ProblemDetail>(`/problems/${encodeURIComponent(ref)}`, { signal });
}

export function setProblemStatus(ref: string, status: ProblemStatus) {
  return apiFetch<Problem>(`/problems/${encodeURIComponent(ref)}/status`, {
    method: "POST",
    body: JSON.stringify({ status }),
  });
}

/** The redacted situation as an Ask Ether prompt. */
export async function problemPrompt(ref: string): Promise<string> {
  const out = await apiFetch<{ prompt: string }>(`/problems/${encodeURIComponent(ref)}/ask`, {
    method: "POST",
    body: "{}",
  });
  return out.prompt;
}

/** Saves the redacted situation as a JSON file. */
export async function downloadProblemBundle(ref: string): Promise<void> {
  const blob = await apiBlob(`${API_BASE}/problems/${encodeURIComponent(ref)}/bundle`);
  const url = URL.createObjectURL(blob);
  const anchor = document.createElement("a");
  anchor.href = url;
  anchor.download = `ether-problem-${ref}.json`;
  anchor.click();
  window.setTimeout(() => URL.revokeObjectURL(url), 1000);
}

/**
 * The plain-words line under a problem's title, when it says more than the
 * title. The raw error stays in the detail's copyable block.
 */
export function problemPlainLine(p: Pick<Problem, "title" | "summary" | "lastError">): string {
  const plain = decisionErrorSummary(p.lastError);
  if (plain && plain !== p.title) return plain;
  return p.summary && p.summary !== p.title ? p.summary : "";
}

/** The problems section of the dashboard, or undefined on an older server. */
export function problemsSummaryOf(
  sections: Record<string, unknown> | undefined,
): ProblemsSummary | undefined {
  const s = sections?.problems;
  if (!s || typeof s !== "object" || typeof (s as ProblemsSummary).open !== "number")
    return undefined;
  return s as ProblemsSummary;
}

/**
 * The sidebar badge: open problems worth a look. Informational ones (a
 * viewer gave up waiting) are listed but do not light the red badge.
 */
export function problemsBadgeCount(c: ProblemCounts | undefined): number {
  return c ? c.critical + c.error + c.warning : 0;
}

/** Open problems as the health dot shows them: errors red, warnings amber. */
export function problemsLevel(c: ProblemCounts | undefined): HealthLevel {
  if (!c) return "unknown";
  if (c.critical + c.error > 0) return "error";
  if (c.warning > 0) return "warn";
  return "ok";
}

export function severityLevel(s: ProblemSeverity): HealthLevel {
  switch (s) {
    case "critical":
    case "error":
      return "error";
    case "warning":
      return "warn";
    default:
      return "unknown";
  }
}

export function categoryLabel(c: string): string {
  switch (c) {
    case "playback":
      return t("Playback");
    case "sources":
      return t("Sources");
    case "server":
      return t("Server");
    case "reports":
      return t("Bad releases");
    default:
      return c;
  }
}

export function severityLabel(s: string): string {
  switch (s) {
    case "critical":
      return t("Critical");
    case "error":
      return t("Error");
    case "warning":
      return t("Warning");
    default:
      return t("Info");
  }
}

export function statusLabel(s: string): string {
  switch (s) {
    case "resolved":
      return t("Resolved");
    case "muted":
      return t("Muted");
    default:
      return t("Open");
  }
}

/** What a recommended fix asks the owner to do. */
export function fixLabel(id: string): string {
  switch (id) {
    case "raise-indexer-limit":
      return t("Raise the indexer's daily limit");
    case "add-indexer":
      return t("Add another indexer to share the load");
    case "check-indexer":
      return t("Check the indexer's settings and status");
    case "wait-recovers":
      return t("Wait: Ether retries on its own and resolves this when it recovers");
    case "check-provider":
      return t("Check the provider's settings and status");
    case "provider-sign-in":
      return t("Update the provider's sign-in details");
    case "provider-quota":
      return t("Raise the plan's limit or add another provider");
    case "debrid-wait":
      return t("Wait for the debrid service to lift its limit");
    case "debrid-account":
      return t("Check the debrid account");
    case "check-plugin":
      return t("Check the plugin");
    case "check-sources":
      return t("Check your sources");
    case "open-logs":
      return t("Read the server logs around this time");
    case "check-quality-profile":
      return t("Loosen the quality profile");
    case "search-releases":
      return t("Check release searching");
    case "block-release":
      return t("Block the release and find another");
    case "check-blocklist":
      return t("Review the blocklist");
    case "check-playback":
      return t("Check video conversion settings");
    case "check-hardware":
      return t("Check hardware acceleration");
    case "raise-stream-limit":
      return t("Raise the stream limit");
    case "check-start-times":
      return t("Look at start times in Experience");
    case "open-history":
      return t("Open the plays in History");
    case "try-another-version":
      return t("Ask the viewer to try another version");
    case "dismiss-report":
      return t("Dismiss the report if the version is fine");
    case "check-backups":
      return t("Check backups");
    case "free-disk":
      return t("Free disk space or lower the cache budget");
    case "check-database":
      return t("Check the database");
    case "check-cluster":
      return t("Check the cluster");
    case "record-problem":
      return t("Record the problem for a bug report");
    default:
      return id;
  }
}
