import { reportReasonLabel } from "../../lib/report-reasons";
import { Badge, cn } from "@braedonsaunders/appkit-ui";
import {
  Activity,
  AlertTriangle,
  ArrowUpRight,
  CheckCircle2,
  ChevronRight,
  Wrench,
} from "lucide-react";
import { useState } from "react";
import { Link } from "react-router-dom";
import { getLocale, t, tn } from "../../i18n";
import type { ProblemLogLine, TimelineEntry } from "../../lib/problems";

const KIND_ICON = {
  occurrence: { Icon: AlertTriangle, tone: "text-warning" },
  event: { Icon: Activity, tone: "text-fg-subtle" },
  action: { Icon: Wrench, tone: "text-info" },
  recovery: { Icon: CheckCircle2, tone: "text-success" },
} as const;

function levelVariant(level: string): "destructive" | "warning" | "info" | "secondary" {
  const v = level.toLowerCase();
  return v.startsWith("err")
    ? "destructive"
    : v.startsWith("warn")
      ? "warning"
      : v === "info"
        ? "info"
        : "secondary";
}

function when(at: string, withDate: boolean): string {
  const d = new Date(at);
  if (Number.isNaN(d.getTime())) return at;
  return withDate
    ? d.toLocaleString(getLocale(), { dateStyle: "medium", timeStyle: "medium" })
    : d.toLocaleTimeString(getLocale());
}

/** Merged occurrences, events and Ether's own actions, oldest first; saved log lines fold under each step. */
export function ProblemTimeline({
  entries,
  serverError,
}: {
  entries: TimelineEntry[];
  serverError: boolean;
}) {
  const ordered = [...entries].sort((a, b) => Date.parse(a.at) - Date.parse(b.at));
  if (!ordered.length) {
    return <p className="text-sm text-fg-muted">{t("Nothing recorded yet.")}</p>;
  }
  return (
    <ol aria-label={t("Timeline")} className="relative ml-2 space-y-4 border-l border-border pl-5">
      {ordered.map((entry, index) => {
        const prev = ordered[index - 1];
        const newDay =
          !prev || new Date(prev.at).toDateString() !== new Date(entry.at).toDateString();
        return (
          <TimelineStep
            key={`${entry.at}-${index}`}
            entry={entry}
            withDate={newDay}
            serverError={serverError}
          />
        );
      })}
    </ol>
  );
}

function TimelineStep({
  entry,
  withDate,
  serverError,
}: {
  entry: TimelineEntry;
  withDate: boolean;
  serverError: boolean;
}) {
  const [open, setOpen] = useState(false);
  const { Icon, tone } = KIND_ICON[entry.kind] ?? KIND_ICON.event;
  const logs = entry.logs ?? [];
  // A step about one Play links to it in Activity › History.
  const playId = entry.detail?.playId || entry.detail?.sessionId;
  const reason = entry.detail?.reportReason;
  let message = entry.text;
  if (reason) message = reportReasonLabel(reason);
  else if (entry.kind === "action" && entry.text === "Report dismissed")
    message = t("Report dismissed");
  else if (entry.kind === "action" && entry.text === "Release blocked")
    message = t("Release blocked");
  else if (entry.text === "Ether's database is on a shared folder")
    message = t("Ether's database is on a shared folder");
  else if (entry.text === "The shared folder is no longer used for the database")
    message = t("The shared folder is no longer used for the database");
  const detail = Object.entries(entry.detail ?? {}).filter(([key, value]) =>
    reason
      ? Boolean(value) && (key === "viewer" || key === "note")
      : !playId || (key !== "playId" && key !== "sessionId"),
  );
  return (
    <li className="relative text-sm" data-timeline-kind={entry.kind}>
      <span
        aria-hidden
        className="absolute -left-[1.85rem] top-0 grid size-5 place-items-center rounded-full border border-border bg-surface"
      >
        <Icon size={11} className={tone} />
      </span>
      <div className="space-y-1">
        <time className="block font-mono text-xs tabular-nums text-fg-subtle" dateTime={entry.at}>
          {when(entry.at, withDate)}
        </time>
        <p className="text-pretty text-fg">
          {serverError && entry.kind === "occurrence"
            ? t("Ether logged this error again")
            : message}
        </p>
        {playId ? (
          <Link
            to={`/activity/history?play=${encodeURIComponent(playId)}`}
            className="inline-flex items-center gap-0.5 text-xs font-medium text-primary hover:underline"
          >
            {t("Open this play")} <ArrowUpRight size={12} />
          </Link>
        ) : null}
        {detail.length ? (
          <dl className="grid grid-cols-[minmax(0,8rem)_1fr] gap-x-3 gap-y-0.5 text-xs">
            {detail.map(([key, value]) => (
              <div key={key} className="contents">
                <dt className="truncate text-fg-muted">
                  {reason ? (key === "viewer" ? t("Viewer") : t("Note")) : key}
                </dt>
                <dd className="min-w-0 break-words text-fg">{value}</dd>
              </div>
            ))}
          </dl>
        ) : null}
        {logs.length ? (
          <div>
            <button
              type="button"
              aria-expanded={open}
              onClick={() => setOpen((v) => !v)}
              className="inline-flex items-center gap-1 rounded-md py-0.5 text-xs font-medium text-fg-muted transition-colors hover:text-fg focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50"
            >
              <ChevronRight
                size={13}
                aria-hidden
                className={cn("transition-transform", open && "rotate-90")}
              />
              {tn(logs.length, "{count} log line", "{count} log lines")}
            </button>
            {open ? <LogLines lines={logs} /> : null}
          </div>
        ) : null}
      </div>
    </li>
  );
}

function LogLines({ lines }: { lines: ProblemLogLine[] }) {
  return (
    <div
      role="log"
      aria-label={t("Saved log lines")}
      className="mt-1.5 max-h-72 overflow-auto rounded-lg border border-border bg-bg-subtle font-mono text-xs"
    >
      {lines.map((line, i) => (
        <div
          key={i}
          className="flex flex-wrap items-baseline gap-x-2 gap-y-0.5 border-b border-border-subtle px-2.5 py-1.5 last:border-b-0"
        >
          <time className="shrink-0 tabular-nums text-fg-subtle" dateTime={line.at}>
            {when(line.at, false)}
          </time>
          <Badge
            variant={levelVariant(line.level)}
            className="w-12 justify-center text-[10px] uppercase"
          >
            {line.level}
          </Badge>
          <span className="min-w-0 flex-1 break-words text-fg">{line.msg}</span>
          {Object.keys(line.attrs ?? {}).length ? (
            <span className="w-full break-words text-fg-muted">
              {Object.entries(line.attrs).map(([k, v]) => (
                <span key={k} className="mr-2">
                  <span className="text-fg-subtle">{k}=</span>
                  {v}
                </span>
              ))}
            </span>
          ) : null}
        </div>
      ))}
    </div>
  );
}
