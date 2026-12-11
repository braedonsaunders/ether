import { Badge, Button, EmptyState, Input, Select, cn } from "@braedonsaunders/appkit-ui";
import { CheckCircle2, RefreshCw, Search } from "lucide-react";
import { useEffect, useState } from "react";
import { useNavigate, useParams, useSearchParams } from "react-router-dom";
import { useAppOptional } from "../../app-context";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { Segmented } from "../../components/fields";
import { DomainPage } from "../../components/layout";
import { StatusDot } from "../../components/status";
import { getLocale, localized, t, tn } from "../../i18n";
import { relativeTime } from "../../lib/format";
import { useAsync, useDebouncedValue, useInterval } from "../../lib/hooks";
import {
  PROBLEM_CATEGORIES,
  PROBLEM_SEVERITIES,
  categoryLabel,
  fetchProblems,
  problemPlainLine,
  severityLabel,
  severityLevel,
  type Problem,
  type ProblemCategory,
  type ProblemFilter,
  type ProblemSeverity,
  type ProblemStatus,
} from "../../lib/problems";
import { ProblemDrawer } from "./ProblemDrawer";
import { filterChipClass } from "../../lib/filter-chip";

const STATUSES = localized(() => [
  { value: "open" as const, label: t("Open") },
  { value: "muted" as const, label: t("Muted") },
  { value: "resolved" as const, label: t("Resolved") },
  { value: "all" as const, label: t("All") },
]);

const PERIODS = localized(() => [
  { value: "", label: t("Any time") },
  { value: "1", label: t("Last hour") },
  { value: "24", label: t("Last 24 hours") },
  { value: "168", label: t("Last 7 days") },
  { value: "720", label: t("Last 30 days") },
]);

function filterOf(params: URLSearchParams): Omit<ProblemFilter, "q"> {
  const status = params.get("status") as ProblemStatus | "all" | null;
  const category = params.get("category") as ProblemCategory | null;
  const severity = params.get("severity") as ProblemSeverity | null;
  return {
    status: status && ["open", "muted", "resolved", "all"].includes(status) ? status : "open",
    category: category && PROBLEM_CATEGORIES.includes(category) ? category : "",
    severity: severity && PROBLEM_SEVERITIES.includes(severity) ? severity : "",
    hours: params.get("hours") ?? "",
  };
}

/**
 * Problems: everything that went wrong, folded into situations so a
 * thousand failed plays read as one line. The newest first.
 */
export default function Problems() {
  const { ref } = useParams();
  const navigate = useNavigate();
  const app = useAppOptional();
  const [params, setParams] = useSearchParams();
  const filter = filterOf(params);
  const [q, setQ] = useState(params.get("q") ?? "");
  const query = useDebouncedValue(q.trim(), 250);
  const list = useAsync(
    (signal) => fetchProblems({ ...filter, q: query }, signal),
    [filter.status, filter.category, filter.severity, filter.hours, query],
  );
  useInterval(() => void list.reload(), 30_000);

  // Search lives in the address too, so a shared link opens the same list.
  useEffect(() => {
    if ((params.get("q") ?? "") === query) return;
    setParams(
      (prev) => {
        const next = new URLSearchParams(prev);
        if (query) next.set("q", query);
        else next.delete("q");
        return next;
      },
      { replace: true },
    );
  }, [query, params, setParams]);

  const setFilter = (key: keyof Omit<ProblemFilter, "q">, value: string, fallback = "") =>
    setParams(
      (prev) => {
        const next = new URLSearchParams(prev);
        if (value && value !== fallback) next.set(key, value);
        else next.delete(key);
        return next;
      },
      { replace: true },
    );

  const search = params.toString() ? `?${params.toString()}` : "";
  const open = (r: string) => navigate(`/problems/${encodeURIComponent(r)}${search}`);
  const changed = () => {
    void list.reload();
    void app?.refreshDashboard();
  };
  const situations = list.data?.situations ?? [];
  const filtered =
    Boolean(query) ||
    filter.status !== "open" ||
    Boolean(filter.category || filter.severity || filter.hours);

  return (
    <DomainPage
      title={t("Problems")}
      description={t(
        "What went wrong on this server, grouped so each problem shows once with everyone it affected.",
      )}
      base="/problems"
      actions={
        <Button variant="outline" size="sm" onClick={() => void list.reload()}>
          <RefreshCw size={14} /> {t("Reload")}
        </Button>
      }
    >
      <div className="space-y-4">
        <div className="flex flex-wrap items-center gap-2">
          <div className="relative min-w-48 flex-1">
            <Search
              size={14}
              className="pointer-events-none absolute left-3 top-1/2 -translate-y-1/2 text-fg-subtle"
              aria-hidden
            />
            <Input
              type="search"
              className="h-9 pl-8"
              placeholder={t("Search problems, viewers, titles or a reference…")}
              value={q}
              onChange={(e) => setQ(e.currentTarget.value)}
              aria-label={t("Search problems")}
            />
          </div>
          <Segmented
            ariaLabel={t("Status")}
            size="sm"
            value={filter.status}
            onChange={(v) => setFilter("status", v, "open")}
            options={STATUSES}
          />
          <Select
            aria-label={t("Severity")}
            className="h-9 w-auto"
            value={filter.severity}
            onChange={(e) => setFilter("severity", e.target.value)}
          >
            <option value="">{t("Any severity")}</option>
            {PROBLEM_SEVERITIES.map((s) => (
              <option key={s} value={s}>
                {s === "info"
                  ? severityLabel(s)
                  : t("{severity} or worse", { severity: severityLabel(s) })}
              </option>
            ))}
          </Select>
          <Select
            aria-label={t("Last seen")}
            className="h-9 w-auto"
            value={filter.hours}
            onChange={(e) => setFilter("hours", e.target.value)}
          >
            {PERIODS.map((p) => (
              <option key={p.value} value={p.value}>
                {p.label}
              </option>
            ))}
          </Select>
        </div>

        <div className="flex flex-wrap gap-1.5" role="group" aria-label={t("Categories")}>
          {(["", ...PROBLEM_CATEGORIES] as const).map((c) => (
            <Button
              key={c || "all"}
              size="sm"
              variant="ghost"
              className={filterChipClass(filter.category === c)}
              aria-pressed={filter.category === c}
              onClick={() => setFilter("category", c)}
            >
              {c ? categoryLabel(c) : t("All")}
            </Button>
          ))}
        </div>

        {list.error && !list.data ? (
          <ErrorPanel error={list.error} onRetry={() => void list.reload()} />
        ) : !list.data ? (
          <LoadingRows rows={5} />
        ) : situations.length === 0 ? (
          <EmptyState
            icon={<CheckCircle2 />}
            title={filtered ? t("Nothing matches these filters") : t("No open problems")}
            description={
              filtered
                ? t("Try a broader filter, or look at resolved problems.")
                : t(
                    "When a play fails, a source stops answering or the server logs an error, it shows up here.",
                  )
            }
          />
        ) : filter.category ? (
          <ProblemList label={t("Problems")} items={situations} active={ref} onOpen={open} />
        ) : (
          <div className="space-y-5">
            {PROBLEM_CATEGORIES.map((c) => {
              const items = situations.filter((p) => p.category === c);
              if (items.length === 0) return null;
              return (
                <section key={c} className="space-y-2">
                  <h2 className="flex items-center gap-2 text-sm font-semibold text-fg">
                    {categoryLabel(c)}
                    <span className="tabular-nums font-normal text-fg-subtle">
                      {items.length.toLocaleString(getLocale())}
                    </span>
                  </h2>
                  <ProblemList label={categoryLabel(c)} items={items} active={ref} onOpen={open} />
                </section>
              );
            })}
          </div>
        )}
      </div>
      <ProblemDrawer
        problemRef={ref ?? null}
        onClose={() => navigate(`/problems${search}`)}
        onOpen={open}
        onChanged={changed}
      />
    </DomainPage>
  );
}

/** One category's problems, or every problem when a category is chosen. */
function ProblemList({
  label,
  items,
  active,
  onOpen,
}: {
  label: string;
  items: Problem[];
  active?: string;
  onOpen: (ref: string) => void;
}) {
  return (
    <ul
      aria-label={label}
      className="divide-y divide-border-subtle overflow-hidden rounded-xl border border-border bg-surface"
    >
      {items.map((p) => (
        <ProblemRow key={p.ref} p={p} active={p.ref === active} onOpen={() => onOpen(p.ref)} />
      ))}
    </ul>
  );
}

function ProblemRow({ p, active, onOpen }: { p: Problem; active: boolean; onOpen: () => void }) {
  const plain = problemPlainLine(p);
  const viewers = p.affected?.viewers?.length ?? 0;
  return (
    <li>
      <button
        type="button"
        onClick={onOpen}
        aria-current={active || undefined}
        className={cn(
          "flex w-full items-start gap-3 px-4 py-3 text-left transition-colors hover:bg-surface-hover focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-ring/50",
          active && "bg-surface-hover",
          p.status !== "open" && "opacity-75",
        )}
      >
        <span className="mt-1.5" title={severityLabel(p.severity)}>
          <StatusDot level={severityLevel(p.severity)} />
          <span className="sr-only">{severityLabel(p.severity)}</span>
        </span>
        <span className="min-w-0 flex-1 space-y-0.5">
          <span className="flex flex-wrap items-center gap-2">
            <span className="min-w-0 font-medium text-fg [overflow-wrap:anywhere]">{p.title}</span>
            <Badge variant="secondary">{categoryLabel(p.category)}</Badge>
            {p.status === "muted" ? <Badge variant="secondary">{t("Muted")}</Badge> : null}
            {p.status === "resolved" ? <Badge variant="success">{t("Resolved")}</Badge> : null}
          </span>
          {plain ? (
            <span className="block text-sm text-fg-muted [overflow-wrap:anywhere]">{plain}</span>
          ) : null}
          <span className="flex flex-wrap gap-x-3 text-xs text-fg-subtle">
            <span>{tn(p.count, "{count} time", "{count} times")}</span>
            {viewers ? (
              <span>{tn(viewers, "{count} viewer affected", "{count} viewers affected")}</span>
            ) : null}
            <span>{t("Last seen {when}", { when: relativeTime(p.lastSeen) })}</span>
            <span className="font-mono">{p.ref}</span>
          </span>
        </span>
      </button>
    </li>
  );
}
