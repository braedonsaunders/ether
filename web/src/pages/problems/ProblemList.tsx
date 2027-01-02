import { PhoneFilters, PhoneSort } from "../../components/PhoneFilters";
import {
  Badge,
  Button,
  Checkbox,
  EmptyState,
  Input,
  SearchSelect,
  cn,
  confirmDialog,
  toast,
} from "@braedonsaunders/appkit-ui";
import { CheckCircle2, History, Search, SlidersHorizontal } from "lucide-react";
import { Fragment, useCallback, useEffect, useMemo, useRef, useState } from "react";
import { useSearchParams } from "react-router-dom";
import { BulkBar } from "../../components/BulkBar";
import { PagedTable, type PagedTableSort } from "../../components/PagedTable";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { StatusDot } from "../../components/status";
import { t, tn } from "../../i18n";
import { pagedTableLabels, searchSelectLabels } from "../../i18n/appkit-labels";
import { useLocale } from "../../i18n/react";
import { errorMessage } from "../../lib/api";
import { formatDateTime, formatNumber, relativeTime } from "../../lib/format";
import { useDebouncedValue, useMediaQuery } from "../../lib/hooks";
import {
  AREA_LABEL,
  SEVERITY_LABEL,
  STATUS_LABEL,
  problemHeadline,
  problemsApi,
  refreshProblemSummary,
  severityLevel,
  useProblemsChanged,
  type ProblemArea,
  type ProblemList as ProblemListResponse,
  type ProblemSummary,
} from "../../lib/problems";
import { ProblemDrawer, statusVariant } from "./ProblemDrawer";

const PAGE = 100;
const SEVERITY_RANK = { critical: 0, warning: 1, info: 2 } as const;

function affectedCounts(p: ProblemSummary): string[] {
  const parts: string[] = [];
  if (p.affected.viewers) parts.push(tn(p.affected.viewers, "{count} viewer", "{count} viewers"));
  if (p.affected.devices) parts.push(tn(p.affected.devices, "{count} device", "{count} devices"));
  if (p.affected.plays) parts.push(tn(p.affected.plays, "{count} Play", "{count} Plays"));
  return parts;
}

type Filter = "" | `severity:${ProblemSummary["severity"]}` | `area:${ProblemArea}`;

/** The ?problem= drawer parameter, so a notification can open one problem directly. */
export function useProblemParam(): [string | null, (id: string | null) => void] {
  const [params, setParams] = useSearchParams();
  const open = (id: string | null) =>
    setParams(
      (prev) => {
        const next = new URLSearchParams(prev);
        if (id) next.set("problem", id);
        else next.delete("problem");
        return next;
      },
      { preventScrollReset: true },
    );
  return [params.get("problem"), open];
}

export type ProblemFilters = Parameters<typeof problemsApi.resolveAll>[0];

export function ProblemList({
  status,
  canChange,
  onCounts,
  onFilters,
  revision,
}: {
  status: "open" | "resolved";
  canChange: boolean;
  onCounts?: (counts: ProblemListResponse["counts"]) => void;
  onFilters?: (filters: ProblemFilters) => void;
  revision: number;
}) {
  const isPhone = useMediaQuery("(max-width: 767px)");
  const [q, setQ] = useState("");
  const query = useDebouncedValue(q.trim(), 250);
  const [filter, setFilter] = useState<Filter>("");
  const [sort, setSort] = useState<PagedTableSort | null>(null);
  const [filterOpen, setFilterOpen] = useState(false);
  const [areas, setAreas] = useState<ProblemArea[]>([]);
  const [items, setItems] = useState<ProblemSummary[] | null>(null);
  const [cursor, setCursor] = useState<string | undefined>();
  const [error, setError] = useState<unknown>(null);
  const [more, setMore] = useState(false);
  const [openId, setOpenId] = useProblemParam();
  // The rows the owner ticked to resolve together.
  const [selection, setSelection] = useState<Set<string>>(new Set());
  const [resolving, setResolving] = useState(false);
  const selectable = status === "open" && canChange;
  useEffect(() => setSelection(new Set()), [status, canChange, revision]);

  const request = useRef<AbortController | null>(null);
  const filters = useMemo(() => {
    const [kind, value] = filter.split(":");
    return {
      q: q.trim(),
      severity: kind === "severity" ? value : undefined,
      area: kind === "area" ? value : undefined,
    };
  }, [q, filter]);
  useEffect(() => onFilters?.(filters), [filters, onFilters]);
  const { severity, area } = filters;
  const params = useMemo(
    () => ({ q: query, severity, area, status, limit: PAGE }),
    [query, severity, area, status],
  );

  const load = useCallback(async () => {
    request.current?.abort();
    const ctl = new AbortController();
    request.current = ctl;
    setMore(false);
    try {
      const r = await problemsApi.list(params, ctl.signal);
      if (ctl.signal.aborted) return;
      setItems(r.items ?? []);
      setAreas(r.areas ?? []);
      setCursor(r.nextCursor || undefined);
      setError(null);
      onCounts?.(r.counts);
    } catch (e) {
      if (!ctl.signal.aborted) setError(e);
    }
  }, [params, onCounts]);
  useEffect(() => {
    setItems(null);
    setCursor(undefined);
    setError(null);
    void load();
    return () => request.current?.abort();
  }, [load, revision]);
  useProblemsChanged(() => void load());

  const loadMore = async () => {
    if (!cursor || more) return;
    const ctl = new AbortController();
    request.current?.abort();
    request.current = ctl;
    setMore(true);
    try {
      const r = await problemsApi.list({ ...params, cursor }, ctl.signal);
      if (ctl.signal.aborted) return;
      setItems((old) => {
        const seen = new Set((old ?? []).map((p) => p.id));
        return [...(old ?? []), ...(r.items ?? []).filter((p) => !seen.has(p.id))];
      });
      setCursor(r.nextCursor || undefined);
    } catch (e) {
      if (!ctl.signal.aborted) setError(errorMessage(e));
    } finally {
      if (!ctl.signal.aborted) setMore(false);
    }
  };

  const locale = useLocale();
  const filterOptions = useMemo(() => {
    const present = new Set(areas);
    return [
      { value: "", label: t("All problems") },
      { value: "severity:critical", label: SEVERITY_LABEL.critical, group: t("Severity") },
      { value: "severity:warning", label: SEVERITY_LABEL.warning, group: t("Severity") },
      { value: "severity:info", label: SEVERITY_LABEL.info, group: t("Severity") },
      ...(Object.keys(AREA_LABEL) as ProblemArea[])
        .filter((area) => present.has(area) || filter === `area:${area}`)
        .map((area) => ({ value: `area:${area}`, label: AREA_LABEL[area], group: t("Area") })),
    ];
  }, [areas, filter, locale]);

  const phoneFilterActive = filter !== "" || sort !== null;

  // Only rows still listed count, so a problem that resolved itself while
  // selected is not sent.
  const selected = selectable ? (items ?? []).filter((p) => selection.has(p.id)) : [];
  const toggle = (id: string) =>
    setSelection((current) => {
      const next = new Set(current);
      if (next.has(id)) next.delete(id);
      else next.add(id);
      return next;
    });
  const resolveSelected = async () => {
    const ids = selected.map((p) => p.id);
    if (!ids.length || resolving) return;
    if (
      !(await confirmDialog({
        title: t("Resolve the selected problems?"),
        message: t("They move to Resolved. If one happens again, Ether reopens it."),
        confirmLabel: t("Resolve"),
      }))
    )
      return;
    setResolving(true);
    try {
      const r = await problemsApi.resolveSelected(ids);
      toast.success(tn(r.resolved, "{count} problem resolved", "{count} problems resolved"));
      setSelection(new Set());
      void load();
      void refreshProblemSummary();
    } catch (e) {
      toast.error(t("That didn't work"), { description: errorMessage(e) });
    } finally {
      setResolving(false);
    }
  };
  const rows = items ?? [];
  const allSelected = rows.length > 0 && selected.length === rows.length;
  // The box answers for its whole cell, so a near miss doesn't open the problem.
  const selectBox = (p: ProblemSummary, className?: string) => (
    <label
      className={cn("flex cursor-pointer items-center justify-center", className)}
      onClick={(e) => e.stopPropagation()}
    >
      <Checkbox
        className="shrink-0"
        aria-label={t("Select {title}", { title: problemHeadline(p) })}
        checked={selection.has(p.id)}
        disabled={resolving}
        onKeyDown={(e) => {
          if (e.key !== "Escape") e.stopPropagation();
        }}
        onChange={() => toggle(p.id)}
      />
    </label>
  );
  const selectAllBox = (
    <Checkbox
      className="shrink-0"
      aria-label={t("Select all")}
      checked={allSelected}
      ref={(box: HTMLInputElement | null) => {
        if (box) box.indeterminate = selected.length > 0 && !allSelected;
      }}
      disabled={resolving}
      onChange={() => setSelection(allSelected ? new Set() : new Set(rows.map((p) => p.id)))}
    />
  );
  return (
    <section aria-label={STATUS_LABEL[status]} className="space-y-3">
      {isPhone ? (
        <>
          <div className="flex flex-nowrap items-center gap-2" role="search">
            <div className="relative min-w-0 flex-1">
              <Search
                size={14}
                className="pointer-events-none absolute left-3 top-1/2 -translate-y-1/2 text-fg-subtle"
                aria-hidden
              />
              <Input
                type="search"
                className="h-10 pl-8"
                placeholder={t("Search problems…")}
                value={q}
                onChange={(e) => setQ(e.currentTarget.value)}
                aria-label={t("Search problems")}
              />
            </div>
            <Button
              type="button"
              size="sm"
              variant="outline"
              className={cn(
                "h-10 shrink-0",
                phoneFilterActive && "border-primary/40 bg-primary-subtle",
              )}
              onClick={() => setFilterOpen(true)}
            >
              <SlidersHorizontal size={14} aria-hidden />
              {t("Filter")}
            </Button>
          </div>
          {selectable && rows.length ? (
            <label className="flex min-h-10 cursor-pointer items-center gap-3 ps-3.5 text-sm text-fg-muted">
              {selectAllBox}
              {t("Select all")}
            </label>
          ) : null}
          <PhoneFilters
            open={filterOpen}
            onClose={() => setFilterOpen(false)}
            active={phoneFilterActive}
            onReset={() => {
              setFilter("");
              setSort(null);
            }}
            resetLabel={t("Clear filters")}
          >
            <div className="space-y-4">
              <div className="space-y-1.5">
                <span className="text-xs font-medium text-fg-muted">{t("Filter")}</span>
                <SearchSelect
                  {...searchSelectLabels()}
                  ariaLabel={t("Filter")}
                  searchable={false}
                  className="w-full"
                  value={filter}
                  onChange={(value) => setFilter(value as Filter)}
                  options={filterOptions}
                />
              </div>
              <PhoneSort sort={sort} setSort={setSort}>
                <option value="">{t("Default")}</option>
                <option value="severity">{t("Severity")}</option>
                <option value="headline">{t("Problem")}</option>
                <option value="affected">{t("Affected")}</option>
                <option value="firstSeen">{t("First seen")}</option>
                <option value="lastSeen">{t("Last seen")}</option>
                <option value="occurrences">{t("Times")}</option>
              </PhoneSort>
            </div>
          </PhoneFilters>
        </>
      ) : (
        <div className="flex flex-wrap items-center gap-2" role="search">
          <div className="relative min-w-0 basis-full flex-1 sm:basis-auto sm:min-w-52 sm:max-w-sm">
            <Search
              size={14}
              className="pointer-events-none absolute left-3 top-1/2 -translate-y-1/2 text-fg-subtle"
              aria-hidden
            />
            <Input
              type="search"
              className="h-9 pl-8"
              placeholder={t("Search problems…")}
              value={q}
              onChange={(e) => setQ(e.currentTarget.value)}
              aria-label={t("Search problems")}
            />
          </div>
          <div className="w-full sm:ml-auto sm:w-auto">
            <SearchSelect
              {...searchSelectLabels()}
              ariaLabel={t("Filter")}
              searchable={false}
              className="w-full sm:w-44"
              value={filter}
              onChange={(value) => setFilter(value as Filter)}
              options={filterOptions}
            />
          </div>
        </div>
      )}

      {error && !items ? (
        <ErrorPanel error={error} onRetry={() => void load()} />
      ) : !items ? (
        <LoadingRows rows={6} />
      ) : (
        <div
          className={cn(
            "[--table-first-column-floor:0px] [&_div:has(>table)]:rounded-none [&_div:has(>table)]:border-0 [&_div:has(>table)]:bg-transparent [&_div:has(>table)]:shadow-none [&_table]:table-fixed [&_th:first-child]:w-10",
            selectable
              ? "[&_table]:min-w-[54.5rem] [&_th:nth-child(2)]:w-10 [&_th:nth-child(2)]:after:w-0! md:max-xl:[&_th:nth-child(3)]:min-w-[16rem] [&_th:nth-child(4)]:w-56 [&_th:nth-child(5)]:w-32 [&_th:nth-child(6)]:w-32 [&_th:nth-child(7)]:w-24 [&_th:nth-child(8)]:w-28 [&_td:nth-child(3)]:max-w-0"
              : "[&_table]:min-w-[52rem] md:max-xl:[&_th:nth-child(2)]:min-w-[16rem] [&_th:nth-child(3)]:w-56 [&_th:nth-child(4)]:w-32 [&_th:nth-child(5)]:w-32 [&_th:nth-child(6)]:w-24 [&_th:nth-child(7)]:w-28 [&_td:nth-child(2)]:max-w-0",
          )}
        >
          <PagedTable<ProblemSummary>
            rows={items}
            rowKey={(p) => p.id}
            pageSize={25}
            onRowClick={(p) => setOpenId(p.id)}
            mobileRowLeading={
              selectable ? (p) => selectBox(p, "shrink-0 self-stretch ps-3.5 pe-1") : undefined
            }
            sort={isPhone ? sort : undefined}
            onSortChange={isPhone ? setSort : undefined}
            hideMobileControls={isPhone}
            labels={pagedTableLabels()}
            empty={
              status === "open" && !query && !filter ? (
                <EmptyState icon={<CheckCircle2 />} title={t("No open problems")} />
              ) : status === "resolved" && !query && !filter ? (
                <EmptyState icon={<History />} title={t("No resolved problems")} />
              ) : (
                <EmptyState icon={<Search />} title={t("No problems match")} />
              )
            }
            columns={[
              ...(selectable && !isPhone
                ? [
                    {
                      key: "select",
                      header: selectAllBox,
                      cell: (p: ProblemSummary) => selectBox(p, "-m-2 p-2"),
                    },
                  ]
                : []),
              {
                key: "severity",
                header: <span className="sr-only">{t("Severity")}</span>,
                mobileRole: "meta",
                mobileLabel: t("Severity"),
                sortValue: (p) => SEVERITY_RANK[p.severity] ?? 3,
                cell: (p) => (
                  <span
                    className="inline-flex items-center gap-1.5"
                    title={SEVERITY_LABEL[p.severity]}
                  >
                    <StatusDot level={severityLevel(p.severity)} />
                    <span className="md:sr-only">{SEVERITY_LABEL[p.severity]}</span>
                  </span>
                ),
              },
              {
                key: "headline",
                header: t("Problem"),
                mobileRole: "primary",
                sortValue: (p) => problemHeadline(p),
                cell: (p) => (
                  <span className="flex min-w-0 items-baseline gap-2" title={problemHeadline(p)}>
                    {p.ref ? (
                      <span className="shrink-0 font-mono text-xs text-fg-subtle">{p.ref}</span>
                    ) : null}
                    <span className="line-clamp-2 min-w-0 break-words font-medium text-fg">
                      {problemHeadline(p)}
                    </span>
                  </span>
                ),
              },
              {
                key: "affected",
                header: t("Affected"),
                mobileRole: "meta",
                sortValue: (p) => p.subject.name,
                cell: (p) => {
                  if (p.client) {
                    return (
                      <span className="block min-w-0 break-words">
                        <span className="block">
                          {[p.client.device, p.client.viewer].filter(Boolean).join(" · ")}
                        </span>
                        <span className="block text-xs text-fg-muted">
                          {[
                            p.client.reportId,
                            p.client.appVersion && `${t("App version")} ${p.client.appVersion}`,
                          ]
                            .filter(Boolean)
                            .join(" · ")}
                        </span>
                      </span>
                    );
                  }
                  const counts = affectedCounts(p);
                  return (
                    <span className="block min-w-0">
                      {p.subject.name ? (
                        <span className="block text-fg max-md:whitespace-normal max-md:break-words md:truncate">
                          {p.subject.name}
                        </span>
                      ) : null}
                      {counts.length ? (
                        <span className="block whitespace-normal text-xs text-fg-muted">
                          {counts.map((count, index) => (
                            <Fragment key={index}>
                              {index > 0 && " "}
                              <span className="whitespace-nowrap">
                                {count}
                                {index < counts.length - 1 && " ·"}
                              </span>
                            </Fragment>
                          ))}
                        </span>
                      ) : null}
                    </span>
                  );
                },
              },
              {
                key: "firstSeen",
                header: t("First seen"),
                mobileRole: "meta",
                sortValue: (p) => Date.parse(p.firstSeen) || 0,
                cell: (p) => (
                  <span className="text-fg-muted" title={formatDateTime(p.firstSeen)}>
                    {relativeTime(p.firstSeen)}
                  </span>
                ),
              },
              {
                key: "lastSeen",
                header: t("Last seen"),
                mobileRole: "meta",
                sortValue: (p) => Date.parse(p.lastSeen) || 0,
                cell: (p) => (
                  <span className="text-fg-muted" title={formatDateTime(p.lastSeen)}>
                    {relativeTime(p.lastSeen)}
                  </span>
                ),
              },
              {
                key: "occurrences",
                header: t("Times"),
                mobileRole: "meta",
                align: "right",
                sortValue: (p) => p.occurrences,
                cell: (p) => <span className="tabular-nums">{formatNumber(p.occurrences)}</span>,
              },
              {
                key: "status",
                header: t("Status"),
                mobileRole: "badge",
                cell: (p) => (
                  <Badge variant={statusVariant(p.status)}>
                    {STATUS_LABEL[p.status] ?? p.status}
                  </Badge>
                ),
              },
            ]}
          />
          {cursor ? (
            <div className="mt-3 flex justify-center">
              <Button variant="outline" size="sm" disabled={more} onClick={() => void loadMore()}>
                {t("Show more")}
              </Button>
            </div>
          ) : null}
        </div>
      )}
      {selected.length ? (
        <>
          {/* Room to scroll the last row clear of the floating bar. */}
          <div className="h-16" aria-hidden />
          <BulkBar
            count={selected.length}
            busy={resolving}
            label={t("Problems")}
            onClear={() => setSelection(new Set())}
          >
            <Button
              type="button"
              size="sm"
              disabled={resolving}
              onClick={() => void resolveSelected()}
            >
              <CheckCircle2 size={14} aria-hidden />
              {`${t("Resolve")} (${formatNumber(selected.length)})`}
            </Button>
          </BulkBar>
        </>
      ) : null}
      <ProblemDrawer
        id={openId}
        onClose={() => setOpenId(null)}
        onChanged={() => void load()}
        onOpenProblem={setOpenId}
        canChange={canChange}
      />
    </section>
  );
}
