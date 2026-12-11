/**
 * Mock Problems (internal/problems): a few situations to browse in the
 * console. Nothing open is worse than info by default, so the fixture
 * server stays "All healthy".
 */
import type {
  Problem,
  ProblemDetail,
  ProblemSeverity,
  ProblemsSummary,
  ProblemStatus,
} from "../lib/problems";

const ago = (minutes: number) => new Date(Date.now() - minutes * 60_000).toISOString();

const RANK: Record<ProblemSeverity, number> = { info: 1, warning: 2, error: 3, critical: 4 };

function seed(): Problem[] {
  return [
    {
      id: 4,
      ref: "P-4",
      key: "playback|play-abandoned|603",
      category: "playback",
      cause: "play-abandoned",
      subject: "603",
      title: "The Matrix never started for ann (left before picture)",
      severity: "info",
      status: "open",
      count: 2,
      firstSeen: ago(180),
      lastSeen: ago(12),
      summary: "Waited 48s on Living Room TV (Plex for LG) and left before the picture",
      affected: {
        viewers: ["ann"],
        titles: ["The Matrix"],
        devices: ["Living Room TV (Plex for LG)"],
      },
    },
    {
      id: 3,
      ref: "P-3",
      key: "reports|viewer-report|relA",
      category: "reports",
      cause: "viewer-report",
      subject: "relA",
      title: "Viewers reported The Signal",
      severity: "warning",
      status: "resolved",
      count: 2,
      firstSeen: ago(60 * 26),
      lastSeen: ago(60 * 20),
      statusAt: ago(60 * 19),
      summary: "Fake: Only a trailer",
      affected: { viewers: ["ann", "bob"], titles: ["The Signal"] },
    },
    {
      id: 2,
      ref: "P-2",
      key: "sources|indexer-limit|NZBGeek",
      category: "sources",
      cause: "indexer-limit",
      subject: "NZBGeek",
      title: "Indexer NZBGeek hit its daily limit",
      severity: "warning",
      status: "resolved",
      count: 14,
      recurrences: 1,
      firstSeen: ago(60 * 48),
      lastSeen: ago(60 * 30),
      statusAt: ago(60 * 29),
      lastError: 'indexer "NZBGeek" hits budget: indexer daily budget exhausted',
      summary: "Searches on NZBGeek were turned away until its limit resets",
      affected: {
        viewers: ["ann", "bob", "carol"],
        titles: ["Dune", "Severance"],
        sources: ["NZBGeek"],
      },
    },
    {
      id: 1,
      ref: "P-1",
      key: "server|server-error|database:sqlite: database is locked after #ms",
      category: "server",
      cause: "server-error",
      subject: "database:sqlite: database is locked after #ms",
      title: "Database: sqlite: database is locked after 5000ms",
      severity: "error",
      status: "muted",
      count: 3,
      firstSeen: ago(60 * 72),
      lastSeen: ago(60 * 70),
      statusAt: ago(60 * 69),
      lastError: "sqlite: database is locked after 5000ms",
      affected: { nodes: ["mock-1"] },
    },
  ];
}

export function createMockProblems(initial?: Problem[]) {
  const situations = initial ? structuredClone(initial) : seed();

  const summary = (): ProblemsSummary => {
    const c = { open: 0, critical: 0, error: 0, warning: 0, info: 0, muted: 0 };
    for (const s of situations) {
      if (s.status === "muted") c.muted++;
      if (s.status !== "open") continue;
      c.open++;
      c[s.severity]++;
    }
    return {
      ...c,
      recent: situations
        .filter((s) => s.status === "open")
        .slice(0, 5)
        .map(({ ref, title, category, cause, subject, severity, count, lastSeen }) => ({
          ref,
          title,
          category,
          cause,
          subject,
          severity,
          count,
          lastSeen,
        })),
    };
  };

  const detail = (s: Problem): ProblemDetail => ({
    situation: s,
    timeline: [
      ...(s.status !== "open" && s.statusAt
        ? [{ at: s.statusAt, type: "status" as const, kind: s.status, message: s.status }]
        : []),
      {
        at: s.lastSeen,
        type: "occurrence" as const,
        kind: "occurrence",
        message: s.summary ?? s.title,
        detail: s.lastError,
        viewer: s.affected.viewers?.[0],
        title: s.affected.titles?.[0],
        playId: s.category === "playback" ? "p1" : undefined,
      },
    ],
    occurrences: [],
    errors: s.lastError ? [s.lastError] : [],
    fixes:
      s.cause === "indexer-limit"
        ? [
            { id: "raise-indexer-limit", href: "/sources/indexers" },
            { id: "add-indexer", href: "/sources/indexers" },
          ]
        : s.cause === "viewer-report"
          ? [{ id: "block-release" }, { id: "dismiss-report" }]
          : s.cause === "play-abandoned"
            ? [
                { id: "check-start-times", href: "/activity/experience" },
                { id: "open-history", href: "/activity/history" },
              ]
            : [{ id: "open-logs", href: "/maintenance/logs?q=database" }],
    related: [],
  });

  const find = (ref: string) => situations.find((s) => s.ref.toLowerCase() === ref.toLowerCase());

  /** Handles /problems routes, or returns undefined for any other path. */
  const handle = (
    method: string,
    p: string,
    url: URL,
    body: unknown,
    json: (body: unknown, status?: number) => Response,
    err: (status: number, code: string, message: string) => Response,
  ): Response | undefined => {
    const m = /^\/problems\/?([^/]*)\/?([^/]*)$/.exec(p);
    if (!m) return undefined;
    const [, ref, action] = m;
    if (!ref) {
      if (method !== "GET") return err(405, "method_not_allowed", "method not allowed");
      const q = url.searchParams;
      const status = q.get("status") || "open";
      const category = q.get("category") || "";
      const severity = (q.get("severity") || "") as ProblemSeverity | "";
      const hours = Number(q.get("hours")) || 0;
      const text = (q.get("q") || "").toLowerCase();
      const list = situations.filter(
        (s) =>
          (status === "all" || s.status === status) &&
          (!category || s.category === category) &&
          (!severity || RANK[s.severity] >= RANK[severity]) &&
          (!hours || Date.parse(s.lastSeen) >= Date.now() - hours * 3600_000) &&
          (!text ||
            [s.ref, s.title, s.subject, s.lastError, s.summary, JSON.stringify(s.affected)]
              .join(" ")
              .toLowerCase()
              .includes(text)),
      );
      return json({ situations: list, summary: summary() });
    }
    const s = find(ref);
    if (!s) return err(404, "not_found", "No such problem.");
    if (!action && method === "GET") return json(detail(s));
    if (action === "status" && method === "POST") {
      const next = (body as { status?: ProblemStatus } | undefined)?.status;
      if (next !== "open" && next !== "resolved" && next !== "muted")
        return err(400, "invalid_status", "Unknown status.");
      s.status = next;
      s.statusAt = new Date().toISOString();
      return json(s);
    }
    if (action === "ask" && method === "POST")
      return json({
        prompt: `Help me understand Ether problem ${s.ref}: ${s.title}. What should I check first?`,
      });
    if (action === "bundle" && method === "GET")
      return json({ generated: new Date().toISOString(), problem: detail(s), summary: summary() });
    return err(405, "method_not_allowed", "method not allowed");
  };

  return { summary, handle };
}
