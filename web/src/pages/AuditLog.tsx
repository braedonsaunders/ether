import {
  Badge,
  Button,
  EmptyState,
  ListNavProvider,
  SearchInput,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@braedonsaunders/appkit-ui";
import { RefreshCw, ShieldCheck } from "lucide-react";
import { useCallback, useEffect, useRef, useState } from "react";
import { useLocation, useNavigate, useSearchParams } from "react-router-dom";
import { Drawer } from "../components/Drawer";
import { ToolbarMultiPicker } from "../components/ToolbarPicker";
import { ErrorPanel, LoadingRows } from "../components/feedback";
import { getLocale, t, tn } from "../i18n";
import { api } from "../lib/api";
import type { AuditLogEntry, AuditLogPage } from "../lib/types";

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
  const { pathname, search } = useLocation();
  const navigate = useNavigate();
  const [params] = useSearchParams();
  const query = params.get("q")?.trim() ?? "";
  const [categories, setCategories] = useState<string[]>([]);
  const category = categories.join(",");
  const [page, setPage] = useState<AuditLogPage | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [loadingMore, setLoadingMore] = useState(false);
  const [open, setOpen] = useState<AuditLogEntry | null>(null);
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

  return (
    <section aria-label={t("Audit log")} className="space-y-4">
      <div className="flex items-center gap-2">
        <ListNavProvider
          value={{
            pathname,
            search: search.slice(1),
            replace: (href) => navigate(href, { replace: true, preventScrollReset: true }),
            push: (href) => navigate(href, { preventScrollReset: true }),
          }}
        >
          <SearchInput
            className="relative min-w-0 flex-1 sm:max-w-sm"
            placeholder={t("Search the audit log…")}
            searchLabel={t("Search the audit log")}
            clearLabel={t("Clear search")}
          />
        </ListNavProvider>
        <div className="ms-auto flex shrink-0 items-center gap-2">
          <ToolbarMultiPicker
            label={t("Category")}
            value={categories}
            onChange={setCategories}
            options={(page?.categories ?? []).map((c) => ({
              value: c.category,
              label: categoryLabel(c.category),
              meta: (
                <span className="tabular-nums text-xs text-fg-subtle">
                  {c.count.toLocaleString(getLocale())}
                </span>
              ),
            }))}
          />
          <Button
            variant="outline"
            size="icon"
            className="size-8"
            aria-label={t("Reload")}
            title={t("Reload")}
            onClick={() => void load()}
          >
            <RefreshCw size={14} />
          </Button>
        </div>
      </div>

      {error ? (
        <ErrorPanel error={error} onRetry={() => void load()} />
      ) : !page ? (
        <LoadingRows rows={6} />
      ) : page.entries.length === 0 ? (
        <EmptyState icon={<ShieldCheck />} title={t("Nothing in the audit log matches")} />
      ) : (
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>{t("Time")}</TableHead>
              <TableHead>{t("Category")}</TableHead>
              <TableHead>{t("Event")}</TableHead>
              <TableHead>{t("Actor")}</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {page.entries.map((entry) => (
              <AuditRow key={entry.id} entry={entry} onOpen={() => setOpen(entry)} />
            ))}
          </TableBody>
        </Table>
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
      <Drawer
        open={open !== null}
        onClose={() => setOpen(null)}
        title={open?.label}
        description={open ? categoryLabel(open.category) : undefined}
        documentTitle={open?.label}
      >
        {open ? (
          <div className="space-y-4">
            <dl className="grid grid-cols-[auto_minmax(0,1fr)] gap-x-4 gap-y-2 text-sm">
              <dt className="text-fg-muted">{t("Time")}</dt>
              <dd>
                <EntryTime entry={open} full />
              </dd>
              {open.actor ? (
                <>
                  <dt className="text-fg-muted">{t("Actor")}</dt>
                  <dd className="break-words">{open.actor}</dd>
                </>
              ) : null}
              {open.target ? (
                <>
                  <dt className="text-fg-muted">{t("Item")}</dt>
                  <dd className="break-words">{open.target}</dd>
                </>
              ) : null}
              <dt className="text-fg-muted">{t("Action")}</dt>
              <dd className="break-words font-mono">{open.action}</dd>
              {open.status ? (
                <>
                  <dt className="text-fg-muted">{t("Status")}</dt>
                  <dd className="tabular-nums">{open.status}</dd>
                </>
              ) : null}
            </dl>
            {open.details ? (
              <section className="space-y-2">
                <h3 className="text-sm font-medium">{t("Details")}</h3>
                <pre className="overflow-auto rounded-md bg-bg-subtle p-3 font-mono text-xs text-fg">
                  {JSON.stringify(open.details, null, 2)}
                </pre>
              </section>
            ) : null}
          </div>
        ) : null}
      </Drawer>
    </section>
  );
}

function EntryTime({ entry, full }: { entry: AuditLogEntry; full?: boolean }) {
  const at = new Date(entry.at);
  const date = at.toLocaleString(getLocale());
  return (
    <time className="whitespace-nowrap tabular-nums" dateTime={entry.at} title={date}>
      {full ? date : at.toLocaleString(getLocale(), { dateStyle: "short", timeStyle: "short" })}
    </time>
  );
}

function AuditRow({ entry, onOpen }: { entry: AuditLogEntry; onOpen: () => void }) {
  return (
    <TableRow className="cursor-pointer" onClick={onOpen}>
      <TableCell className="w-36 text-fg-muted">
        <EntryTime entry={entry} />
      </TableCell>
      <TableCell className="w-44">
        <Badge variant="secondary">{categoryLabel(entry.category)}</Badge>
      </TableCell>
      <TableCell>
        <button
          type="button"
          aria-haspopup="dialog"
          className="text-left font-medium text-fg hover:underline"
        >
          {entry.label}
        </button>
        {entry.target ? <span className="break-words text-fg-muted"> · {entry.target}</span> : null}
        {entry.category === "console" ? (
          <Badge variant={methodVariant(entry.action)} className="ml-2 align-middle">
            {entry.action.startsWith("DELETE ") ? t("Removed") : t("Changed")}
          </Badge>
        ) : null}
      </TableCell>
      <TableCell className="w-40 break-words text-fg-muted">{entry.actor ?? "—"}</TableCell>
    </TableRow>
  );
}
