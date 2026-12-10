import { Badge, Button, EmptyState, Input, cn } from "@braedonsaunders/appkit-ui";
import { ChevronDown, ChevronRight, RefreshCw, Search, ShieldCheck } from "lucide-react";
import { useCallback, useEffect, useRef, useState } from "react";
import { ErrorPanel, LoadingRows } from "../components/feedback";
import { getLocale, t, tn } from "../i18n";
import { api } from "../lib/api";
import { useDebouncedValue } from "../lib/hooks";
import type { AuditLogEntry, AuditLogPage } from "../lib/types";
import { filterChipClass } from "../lib/filter-chip";

const PAGE = 50;

/** The name a category goes by in the filter; unknown ones show as stored. */
export function categoryLabel(category: string): string {
  switch (category) {
    case "console":
      return t("Console changes");
    case "auth":
      return t("Sign-ins");
    case "playback":
      return t("Playback");
    case "plugin":
      return t("Plugins");
    case "system":
      return t("System");
    case "library":
      return t("Library");
    case "viewer":
      return t("Viewers");
    case "livetv":
      return t("Live TV");
    default:
      return category;
  }
}

function methodVariant(action: string): "destructive" | "warning" | "info" | "secondary" {
  if (action.startsWith("DELETE ")) return "destructive";
  if (action.startsWith("PUT ") || action.startsWith("PATCH ")) return "warning";
  if (action.startsWith("POST ")) return "info";
  return "secondary";
}

/**
 * Audit log: every change made in the console and every notable event, newest
 * first, searchable and filtered by category. Request bodies are never
 * stored, and event payloads have their secret fields masked.
 */
export default function AuditLog() {
  const [q, setQ] = useState("");
  const query = useDebouncedValue(q.trim(), 250);
  const [category, setCategory] = useState("");
  const [page, setPage] = useState<AuditLogPage | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [loadingMore, setLoadingMore] = useState(false);
  const [open, setOpen] = useState<Set<number>>(() => new Set());
  const request = useRef(0);

  const load = useCallback(async () => {
    const id = ++request.current;
    try {
      const next = await api.auditlog({ q: query, category, limit: PAGE });
      if (id !== request.current) return;
      setPage(next);
      setError(null);
    } catch (e) {
      if (id === request.current) setError(e);
    }
  }, [query, category]);

  useEffect(() => {
    void load();
  }, [load]);

  const more = async () => {
    if (!page?.next) return;
    const id = request.current;
    setLoadingMore(true);
    try {
      const next = await api.auditlog({ q: query, category, before: page.next, limit: PAGE });
      if (id !== request.current) return;
      setPage({ ...next, entries: [...page.entries, ...next.entries] });
    } catch (e) {
      setError(e);
    } finally {
      setLoadingMore(false);
    }
  };

  const toggle = (id: number) =>
    setOpen((prev) => {
      const next = new Set(prev);
      if (next.has(id)) next.delete(id);
      else next.add(id);
      return next;
    });

  const total = page?.categories.reduce((sum, c) => sum + c.count, 0) ?? 0;
  const filters = [{ category: "", count: total }, ...(page?.categories ?? [])];

  return (
    <section aria-label={t("Audit log")} className="space-y-4">
      <div className="flex items-center gap-2">
        <div className="relative min-w-0 flex-1">
          <Search
            size={14}
            className="pointer-events-none absolute left-3 top-1/2 -translate-y-1/2 text-fg-subtle"
            aria-hidden
          />
          <Input
            type="search"
            className="h-9 pl-8"
            placeholder={t("Search the audit log…")}
            value={q}
            onChange={(e) => setQ(e.currentTarget.value)}
            aria-label={t("Search the audit log")}
          />
        </div>
        <Button variant="outline" size="sm" onClick={() => void load()}>
          <RefreshCw size={14} /> {t("Reload")}
        </Button>
      </div>

      <div className="flex flex-wrap gap-1.5" role="group" aria-label={t("Categories")}>
        {filters.map((c) => (
          <Button
            key={c.category || "all"}
            size="sm"
            variant="ghost"
            className={filterChipClass(category === c.category)}
            aria-pressed={category === c.category}
            onClick={() => setCategory(c.category)}
          >
            {c.category ? categoryLabel(c.category) : t("All")}
            <span className="ml-1 tabular-nums text-fg-subtle">
              {c.count.toLocaleString(getLocale())}
            </span>
          </Button>
        ))}
      </div>

      {error ? (
        <ErrorPanel error={error} onRetry={() => void load()} />
      ) : !page ? (
        <LoadingRows rows={6} />
      ) : page.entries.length === 0 ? (
        <EmptyState
          icon={<ShieldCheck />}
          title={t("Nothing in the audit log matches")}
          description={
            query || category
              ? t("Try a broader filter.")
              : t("Changes and events will show here as they happen.")
          }
        />
      ) : (
        <ul className="overflow-hidden rounded-xl border border-border bg-surface">
          {page.entries.map((e) => (
            <Row key={e.id} entry={e} open={open.has(e.id)} onToggle={() => toggle(e.id)} />
          ))}
        </ul>
      )}

      {page?.next ? (
        <div className="flex justify-center">
          <Button variant="outline" size="sm" disabled={loadingMore} onClick={() => void more()}>
            {t("Load more")}
          </Button>
        </div>
      ) : page && page.entries.length > 0 ? (
        <p className="text-center text-xs text-fg-subtle">
          {tn(page.entries.length, "{count} entry shown.", "{count} entries shown.")}
        </p>
      ) : null}
    </section>
  );
}

function Row({
  entry,
  open,
  onToggle,
}: {
  entry: AuditLogEntry;
  open: boolean;
  onToggle: () => void;
}) {
  const at = new Date(entry.at);
  const isConsole = entry.category === "console";
  const method = isConsole ? entry.action.split(" ")[0] : "";
  const change = method === "DELETE" ? t("Removed") : t("Changed");
  const expandable = Boolean(entry.details) || isConsole || entry.action !== entry.label;
  return (
    <li className="border-b border-border-subtle last:border-b-0" data-auditlog-entry="">
      <button
        type="button"
        className={cn(
          "flex w-full flex-wrap items-baseline gap-x-3 gap-y-1 px-3 py-2 text-left text-sm",
          expandable && "hover:bg-surface-hover",
        )}
        aria-expanded={expandable ? open : undefined}
        disabled={!expandable}
        onClick={onToggle}
      >
        <span className="flex shrink-0 items-center gap-2">
          {expandable ? (
            open ? (
              <ChevronDown size={14} className="text-fg-subtle" aria-hidden />
            ) : (
              <ChevronRight size={14} className="text-fg-subtle" aria-hidden />
            )
          ) : (
            <span className="w-3.5" aria-hidden />
          )}
          <time
            className="tabular-nums text-fg-subtle"
            dateTime={entry.at}
            title={at.toLocaleString(getLocale())}
          >
            {at.toLocaleString(getLocale(), { dateStyle: "short", timeStyle: "short" })}
          </time>
          <Badge variant="secondary" className="text-[10px]">
            {categoryLabel(entry.category)}
          </Badge>
          {method ? (
            <Badge variant={methodVariant(entry.action)} className="text-[10px]">
              {change}
            </Badge>
          ) : null}
        </span>
        <span className="min-w-0 flex-1 break-words text-fg">
          {entry.label}
          {entry.target ? <span className="text-fg-muted"> · {entry.target}</span> : null}
        </span>
        {entry.actor ? <span className="text-xs text-fg-muted">{entry.actor}</span> : null}
      </button>
      {open ? (
        <div className="space-y-1 px-9 pb-3 text-xs text-fg-muted">
          <div className="font-mono">
            {entry.action}
            {entry.status ? ` → ${entry.status}` : ""}
          </div>
          {entry.details ? (
            <pre className="max-h-64 overflow-auto rounded-md bg-bg-subtle p-2 font-mono text-[11px] text-fg">
              {JSON.stringify(entry.details, null, 2)}
            </pre>
          ) : null}
        </div>
      ) : null}
    </li>
  );
}
